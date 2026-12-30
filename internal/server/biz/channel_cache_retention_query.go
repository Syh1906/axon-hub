package biz

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/trace"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
)

func (s *ChannelCacheRetentionService) resolveRawDataCoverage(ctx context.Context, projectID int, windowStart time.Time) (*time.Time, bool, error) {
	nowUTC := s.now().UTC()

	var policyCutoff *time.Time
	policy, err := s.system.StoragePolicy(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("load storage policy: %w", err)
	}
	for _, opt := range policy.CleanupOptions {
		if (opt.ResourceType == CleanupResourceRequests || opt.ResourceType == CleanupResourceUsageLogs) && opt.Enabled && opt.CleanupDays > 0 {
			cutoff := nowUTC.AddDate(0, 0, -opt.CleanupDays)
			if policyCutoff == nil || cutoff.After(*policyCutoff) {
				c := cutoff
				policyCutoff = &c
			}
		}
	}

	archiveQuery := s.client.UsageArchive.Query().
		Select(usagearchive.FieldOccurredAt).
		Where(usagearchive.KindIn(usagearchive.KindRequest, usagearchive.KindUsage))
	if projectID > 0 {
		archiveQuery.Where(usagearchive.ProjectIDEQ(projectID))
	}
	latestArchive, err := archiveQuery.Order(ent.Desc(usagearchive.FieldOccurredAt)).First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, fmt.Errorf("query latest usage archive: %w", err)
	}
	var latestArchivedAt *time.Time
	if latestArchive != nil {
		t := latestArchive.OccurredAt.UTC()
		latestArchivedAt = &t
	}

	cleanupBoundary := maxTimePtr(policyCutoff, latestArchivedAt)
	if cleanupBoundary != nil {
		partial := (policyCutoff != nil && policyCutoff.After(windowStart)) ||
			(latestArchivedAt != nil && !latestArchivedAt.Before(windowStart))
		return cleanupBoundary, partial, nil
	}

	// No retention cleanup configured and no archived request/usage rows exist.
	// Report the earliest raw timestamp if present, with partialRawCoverage=false
	// so callers can distinguish "no historical traffic" from "cleaned up history".
	usageQuery := s.client.UsageLog.Query().Select(usagelog.FieldCreatedAt)
	reqQuery := s.client.Request.Query().Select(request.FieldCreatedAt)
	if projectID > 0 {
		usageQuery.Where(usagelog.ProjectIDEQ(projectID))
		reqQuery.Where(request.ProjectIDEQ(projectID))
	}

	earliestUsage, err := usageQuery.Order(ent.Asc(usagelog.FieldCreatedAt)).First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, fmt.Errorf("query earliest usage log: %w", err)
	}
	earliestReq, err := reqQuery.Order(ent.Asc(request.FieldCreatedAt)).First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, fmt.Errorf("query earliest request: %w", err)
	}

	var earliestRaw *time.Time
	if earliestUsage != nil {
		t := earliestUsage.CreatedAt.UTC()
		earliestRaw = &t
	}
	if earliestReq != nil {
		t := earliestReq.CreatedAt.UTC()
		if earliestRaw == nil || t.Before(*earliestRaw) {
			earliestRaw = &t
		}
	}

	return earliestRaw, false, nil
}

func (s *ChannelCacheRetentionService) queryFullUsageAgg(ctx context.Context, q parsedCacheRetentionQuery) ([]fullUsageAggRow, error) {
	channelChunks := lo.Chunk(q.channelIDs, cacheRetentionBatchSize)
	if len(channelChunks) == 0 {
		channelChunks = [][]int{nil}
	}
	modelChunks := lo.Chunk(q.modelIDs, cacheRetentionBatchSize)
	if len(modelChunks) == 0 {
		modelChunks = [][]string{nil}
	}

	merged := make(map[channelModelKey]fullUsageAggRow)
	for _, chChunk := range channelChunks {
		for _, mChunk := range modelChunks {
			rows, err := s.queryFullUsageAggChunk(ctx, q.projectID, q.windowStart, q.windowEnd, chChunk, mChunk)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				key := channelModelKey{channelID: row.ChannelID, modelID: row.ModelID}
				existing := merged[key]
				existing.ChannelID = row.ChannelID
				existing.ModelID = row.ModelID
				existing.RequestCount += row.RequestCount
				existing.TotalInputTokens += row.TotalInputTokens
				existing.TotalCachedTokens += row.TotalCachedTokens
				merged[key] = existing
			}
		}
	}

	result := make([]fullUsageAggRow, 0, len(merged))
	for _, row := range merged {
		result = append(result, row)
	}
	return result, nil
}

func (s *ChannelCacheRetentionService) queryFullUsageAggChunk(
	ctx context.Context,
	projectID int,
	windowStart, windowEnd time.Time,
	channelIDs []int,
	modelIDs []string,
) ([]fullUsageAggRow, error) {
	var rows []fullUsageAggRow
	query := s.client.UsageLog.Query().
		Where(
			usagelog.CreatedAtGTE(windowStart),
			usagelog.CreatedAtLT(windowEnd),
		)
	if projectID > 0 {
		query.Where(usagelog.ProjectIDEQ(projectID))
	}
	if len(channelIDs) > 0 {
		query.Where(usagelog.ChannelIDIn(channelIDs...))
	}

	err := query.Modify(func(sel *sql.Selector) {
		modelExpr := "TRIM(" + sel.C(usagelog.FieldModelID) + ")"
		cachedExpr := "COALESCE(" + sel.C(usagelog.FieldPromptCachedTokens) + ", 0)"
		sel.Where(sql.And(
			sql.NotNull(sel.C(usagelog.FieldChannelID)),
			sql.GT(sel.C(usagelog.FieldChannelID), 0),
			sql.ExprP(modelExpr+" <> ''"),
			sql.GTE(sel.C(usagelog.FieldPromptTokens), 0),
			sql.ExprP(cachedExpr+" >= 0"),
			sql.ExprP(cachedExpr+" <= "+sel.C(usagelog.FieldPromptTokens)),
		))
		if len(modelIDs) > 0 {
			args := make([]any, len(modelIDs))
			for i, m := range modelIDs {
				args[i] = m
			}
			sel.Where(sql.In(modelExpr, args...))
		}
		sel.Select(
			sel.C(usagelog.FieldChannelID),
			sql.As(modelExpr, "model_id"),
			sql.As(sql.Count("*"), "request_count"),
			sql.As("COALESCE(SUM("+sel.C(usagelog.FieldPromptTokens)+"), 0)", "total_input_tokens"),
			sql.As("COALESCE(SUM("+sel.C(usagelog.FieldPromptCachedTokens)+"), 0)", "total_cached_tokens"),
		).GroupBy(sel.C(usagelog.FieldChannelID), modelExpr)
	}).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("aggregate channel model usage: %w", err)
	}
	return rows, nil
}

var retentionRequestSelectFields = []string{
	request.FieldID,
	request.FieldProjectID,
	request.FieldSource,
	request.FieldAPIKeyID,
	request.FieldUserID,
	request.FieldClientSessionID,
	request.FieldRoutingThreadID,
	request.FieldTraceID,
	request.FieldChannelID,
	request.FieldResultExecutionID,
	request.FieldStatus,
	request.FieldFailure,
	request.FieldBillingDispatched,
	request.FieldCreatedAt,
	request.FieldMetricsLatencyMs,
}

func sessionEligibleRequestPredicate(r *sql.SelectTable) *sql.Predicate {
	return sql.Or(
		sql.And(sql.NotNull(r.C(request.FieldClientSessionID)), sql.ExprP("TRIM("+r.C(request.FieldClientSessionID)+") <> ''")),
		sql.And(sql.NotNull(r.C(request.FieldRoutingThreadID)), sql.GT(r.C(request.FieldRoutingThreadID), 0)),
		sql.And(sql.NotNull(r.C(request.FieldTraceID)), sql.GT(r.C(request.FieldTraceID), 0)),
	)
}

func (s *ChannelCacheRetentionService) queryInWindowSessionRequests(
	ctx context.Context,
	projectID int,
	start, end time.Time,
	allowedModels []string,
) ([]*ent.Request, error) {
	modelChunks := lo.Chunk(allowedModels, cacheRetentionBatchSize)
	if len(modelChunks) == 0 {
		modelChunks = [][]string{nil}
	}

	reqs := make([]*ent.Request, 0)
	seen := make(map[int]struct{})
	for _, mChunk := range modelChunks {
		query := s.client.Request.Query().
			Select(retentionRequestSelectFields...).
			Where(
				request.StatusIn(request.StatusCompleted, request.StatusFailed, request.StatusCanceled),
				request.SourceIn(request.SourceAPI, request.SourcePlayground),
			).
			Modify(func(sel *sql.Selector) {
				d := sql.Dialect(sel.Dialect())
				r := sql.Table(request.Table)
				r.SetDialect(sel.Dialect())
				sel.Where(sessionEligibleRequestPredicate(r))

				// Anchor window membership on execution start time so in-window loading,
				// cross-boundary intermediate recovery, and predecessor lookback all share
				// the same execution CreatedAt timeline.
				re := sql.Table(requestexecution.Table).As("wm")
				re.SetDialect(sel.Dialect())
				existsPreds := []*sql.Predicate{
					sql.ColumnsEQ(re.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
					sql.GTE(re.C(requestexecution.FieldCreatedAt), start),
					sql.LT(re.C(requestexecution.FieldCreatedAt), end),
				}
				if projectID > 0 {
					existsPreds = append(existsPreds, sql.EQ(re.C(requestexecution.FieldProjectID), projectID))
				}
				if len(mChunk) > 0 {
					modelArgs := make([]any, len(mChunk))
					for i, m := range mChunk {
						modelArgs[i] = m
					}
					existsPreds = append(existsPreds, sql.In("TRIM("+re.C(requestexecution.FieldModelID)+")", modelArgs...))
				}
				sel.Where(sql.Exists(d.Select(re.C(requestexecution.FieldID)).From(re).Where(sql.And(existsPreds...))))
			}).
			Order(ent.Asc(request.FieldCreatedAt), ent.Asc(request.FieldID))

		if projectID > 0 {
			query.Where(request.ProjectIDEQ(projectID))
		}

		chunkReqs, err := query.All(ctx)
		if err != nil {
			return nil, fmt.Errorf("query in-window session requests: %w", err)
		}
		for _, r := range chunkReqs {
			if _, ok := seen[r.ID]; !ok {
				seen[r.ID] = struct{}{}
				reqs = append(reqs, r)
			}
		}
	}

	// Also include requests whose execution started before windowStart but completed and
	// persisted usage_log inside [start, end), so adjacent windows never drop boundary turns.
	crossBoundaryIDs, err := s.queryCrossBoundaryUsageRequestIDs(ctx, projectID, start, end, allowedModels)
	if err != nil {
		return nil, err
	}
	if len(crossBoundaryIDs) > 0 {
		crossBoundaryReqs, err := s.loadRequestsByIDs(ctx, projectID, crossBoundaryIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range crossBoundaryReqs {
			if _, ok := seen[r.ID]; !ok {
				reqs = append(reqs, r)
				seen[r.ID] = struct{}{}
			}
		}
	}

	return reqs, nil
}

// querySessionWindowRangeBatch loads requests whose execution started in [rangeStart, rangeEnd)
// for a batch of cross-boundary sessions (bounded by cacheRetentionBatchSize per query so no
// per-session N+1 queries occur).
func (s *ChannelCacheRetentionService) querySessionWindowRangeBatch(
	ctx context.Context,
	projectID int,
	rangeStart, rangeEnd time.Time,
	allowedModels []string,
	kind sessionKind,
	clientSessions []string,
	threadIDs []int,
	threadTraceIDs []int,
	traceIDs []int,
) ([]*ent.Request, error) {
	modelChunks := lo.Chunk(allowedModels, cacheRetentionBatchSize)
	if len(modelChunks) == 0 {
		modelChunks = [][]string{nil}
	}

	traceChunks := [][]int{nil}
	if kind == sessionKindThread && len(threadTraceIDs) > 0 {
		traceChunks = lo.Chunk(threadTraceIDs, cacheRetentionBatchSize)
	}

	reqs := make([]*ent.Request, 0)
	seen := make(map[int]struct{})
	for _, mChunk := range modelChunks {
		for tcIdx, tc := range traceChunks {
			query := s.client.Request.Query().
				Select(retentionRequestSelectFields...).
				Where(
					request.StatusIn(request.StatusCompleted, request.StatusFailed, request.StatusCanceled),
					request.SourceIn(request.SourceAPI, request.SourcePlayground),
				).
				Modify(func(sel *sql.Selector) {
					d := sql.Dialect(sel.Dialect())
					r := sql.Table(request.Table)
					r.SetDialect(sel.Dialect())
					switch kind {
					case sessionKindClient:
						args := make([]any, len(clientSessions))
						for i, v := range clientSessions {
							args[i] = v
						}
						sel.Where(sql.And(
							sql.NotNull(r.C(request.FieldClientSessionID)),
							sql.In("TRIM("+r.C(request.FieldClientSessionID)+")", args...),
						))
					case sessionKindThread:
						var threadMatch *sql.Predicate
						switch {
						case tcIdx == 0 && len(tc) > 0:
							threadMatch = sql.Or(
								sql.InInts(r.C(request.FieldRoutingThreadID), threadIDs...),
								sql.And(sql.IsNull(r.C(request.FieldRoutingThreadID)), sql.InInts(r.C(request.FieldTraceID), tc...)),
							)
						case len(tc) > 0:
							threadMatch = sql.And(sql.IsNull(r.C(request.FieldRoutingThreadID)), sql.InInts(r.C(request.FieldTraceID), tc...))
						default:
							threadMatch = sql.InInts(r.C(request.FieldRoutingThreadID), threadIDs...)
						}
						sel.Where(sql.And(
							sql.Or(sql.IsNull(r.C(request.FieldClientSessionID)), sql.ExprP("TRIM("+r.C(request.FieldClientSessionID)+") = ''")),
							threadMatch,
						))
					case sessionKindTrace:
						sel.Where(sql.And(
							sql.Or(sql.IsNull(r.C(request.FieldClientSessionID)), sql.ExprP("TRIM("+r.C(request.FieldClientSessionID)+") = ''")),
							sql.Or(sql.IsNull(r.C(request.FieldRoutingThreadID)), sql.LTE(r.C(request.FieldRoutingThreadID), 0)),
							sql.InInts(r.C(request.FieldTraceID), traceIDs...),
						))
					}

					re := sql.Table(requestexecution.Table).As("wm")
					re.SetDialect(sel.Dialect())
					existsPreds := []*sql.Predicate{
						sql.ColumnsEQ(re.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
						sql.GTE(re.C(requestexecution.FieldCreatedAt), rangeStart),
						sql.LT(re.C(requestexecution.FieldCreatedAt), rangeEnd),
					}
					if projectID > 0 {
						existsPreds = append(existsPreds, sql.EQ(re.C(requestexecution.FieldProjectID), projectID))
					}
					if len(mChunk) > 0 {
						modelArgs := make([]any, len(mChunk))
						for i, m := range mChunk {
							modelArgs[i] = m
						}
						existsPreds = append(existsPreds, sql.In("TRIM("+re.C(requestexecution.FieldModelID)+")", modelArgs...))
					}
					sel.Where(sql.Exists(d.Select(re.C(requestexecution.FieldID)).From(re).Where(sql.And(existsPreds...))))
				})
			if projectID > 0 {
				query.Where(request.ProjectIDEQ(projectID))
			}
			rows, err := query.All(ctx)
			if err != nil {
				return nil, fmt.Errorf("query cross-boundary intermediate session requests: %w", err)
			}
			for _, r := range rows {
				if _, ok := seen[r.ID]; !ok {
					seen[r.ID] = struct{}{}
					reqs = append(reqs, r)
				}
			}
		}
	}
	return reqs, nil
}

func (s *ChannelCacheRetentionService) queryCrossBoundaryUsageRequestIDs(
	ctx context.Context,
	projectID int,
	start, end time.Time,
	allowedModels []string,
) ([]int, error) {
	modelChunks := lo.Chunk(allowedModels, cacheRetentionBatchSize)
	if len(modelChunks) == 0 {
		return nil, nil
	}

	idSet := make(map[int]struct{})
	for _, mChunk := range modelChunks {
		var rows []struct {
			RequestID int `json:"request_id"`
		}
		err := s.client.UsageLog.Query().Modify(func(q *sql.Selector) {
			d := sql.Dialect(q.Dialect())
			u := sql.Table(usagelog.Table).As("cu")
			r := sql.Table(request.Table).As("cr")
			ce := sql.Table(requestexecution.Table).As("ce")
			u.SetDialect(q.Dialect())
			r.SetDialect(q.Dialect())
			ce.SetDialect(q.Dialect())

			modelExpr := "TRIM(" + u.C(usagelog.FieldModelID) + ")"
			modelArgs := make([]any, len(mChunk))
			for i, m := range mChunk {
				modelArgs[i] = m
			}

			cePreds := []*sql.Predicate{
				sql.ColumnsEQ(ce.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
				sql.LT(ce.C(requestexecution.FieldCreatedAt), start),
			}
			if projectID > 0 {
				cePreds = append(cePreds, sql.EQ(ce.C(requestexecution.FieldProjectID), projectID))
			}

			preds := []*sql.Predicate{
				sql.GTE(u.C(usagelog.FieldCreatedAt), start),
				sql.LT(u.C(usagelog.FieldCreatedAt), end),
				sql.Exists(d.Select(ce.C(requestexecution.FieldID)).From(ce).Where(sql.And(cePreds...))),
				RequestSessionFinished(r),
				sql.In(r.C(request.FieldSource), request.SourceAPI, request.SourcePlayground),
				sessionEligibleRequestPredicate(r),
				sql.In(modelExpr, modelArgs...),
			}
			if projectID > 0 {
				preds = append(preds,
					sql.EQ(u.C(usagelog.FieldProjectID), projectID),
					sql.EQ(r.C(request.FieldProjectID), projectID),
				)
			}

			*q = *d.Select(sql.As(u.C(usagelog.FieldRequestID), "request_id")).
				Distinct().
				From(u).
				Join(r).On(u.C(usagelog.FieldRequestID), r.C(request.FieldID)).
				Where(sql.And(preds...))
		}).Scan(ctx, &rows)
		if err != nil {
			return nil, fmt.Errorf("query cross-boundary usage request IDs: %w", err)
		}
		for _, row := range rows {
			if row.RequestID > 0 {
				idSet[row.RequestID] = struct{}{}
			}
		}
	}

	ids := lo.Keys(idSet)
	slices.Sort(ids)
	return ids, nil
}

func (s *ChannelCacheRetentionService) loadRequestsByIDs(ctx context.Context, projectID int, ids []int) ([]*ent.Request, error) {
	result := make([]*ent.Request, 0, len(ids))
	for _, chunk := range lo.Chunk(ids, cacheRetentionBatchSize) {
		q := s.client.Request.Query().
			Select(retentionRequestSelectFields...).
			Where(request.IDIn(chunk...))
		if projectID > 0 {
			q.Where(request.ProjectIDEQ(projectID))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return nil, fmt.Errorf("load requests by IDs: %w", err)
		}
		result = append(result, rows...)
	}
	return result, nil
}

func (s *ChannelCacheRetentionService) queryCrossWindowPredecessors(
	ctx context.Context,
	projectID int,
	windowStart time.Time,
	allowedModels []string,
	clientSessionCutoffs map[string]time.Time,
	threadCutoffs map[int]time.Time,
	standaloneTraceCutoffs map[int]time.Time,
) ([]*ent.Request, map[int]int, error) {
	priorIDSet := make(map[int]struct{})
	extraReqs := make([]*ent.Request, 0)

	type clientCutoff struct {
		sess   string
		cutoff time.Time
	}
	type intCutoff struct {
		id     int
		cutoff time.Time
	}

	// Separate regular sessions (cutoff == windowStart) from cross-boundary sessions
	// (cutoff < windowStart), batching both in chunks of cacheRetentionBatchSize.
	regularClients := make([]string, 0, len(clientSessionCutoffs))
	crossClients := make([]clientCutoff, 0)
	for sess, cutoff := range clientSessionCutoffs {
		if !cutoff.Before(windowStart) {
			regularClients = append(regularClients, sess)
			continue
		}
		crossClients = append(crossClients, clientCutoff{sess: sess, cutoff: cutoff})
	}
	slices.SortFunc(crossClients, func(a, b clientCutoff) int {
		if c := a.cutoff.Compare(b.cutoff); c != 0 {
			return c
		}
		return strings.Compare(a.sess, b.sess)
	})
	for _, chunk := range lo.Chunk(crossClients, cacheRetentionBatchSize) {
		chunkCutoff := chunk[0].cutoff
		sessBatch := make([]string, len(chunk))
		for i, item := range chunk {
			sessBatch[i] = item.sess
		}
		midReqs, err := s.querySessionWindowRangeBatch(ctx, projectID, chunkCutoff, windowStart, allowedModels, sessionKindClient, sessBatch, nil, nil, nil)
		if err != nil {
			return nil, nil, err
		}
		extraReqs = append(extraReqs, midReqs...)
		ids, err := s.queryPriorIDsByClientSession(ctx, projectID, chunkCutoff, allowedModels, sessBatch)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range ids {
			priorIDSet[id] = struct{}{}
		}
	}
	slices.Sort(regularClients)
	for _, chunk := range lo.Chunk(regularClients, cacheRetentionBatchSize) {
		ids, err := s.queryPriorIDsByClientSession(ctx, projectID, windowStart, allowedModels, chunk)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range ids {
			priorIDSet[id] = struct{}{}
		}
	}

	// 2. Thread predecessors (include all traces belonging to active threads)
	traceThreadMap := make(map[int]int)
	if len(threadCutoffs) > 0 {
		allThreadIDs := lo.Keys(threadCutoffs)
		slices.Sort(allThreadIDs)
		tracesByThread := make(map[int][]int, len(allThreadIDs))
		for _, chunk := range lo.Chunk(allThreadIDs, cacheRetentionBatchSize) {
			tq := s.client.Trace.Query().Select(trace.FieldID, trace.FieldThreadID).Where(trace.ThreadIDIn(chunk...))
			if projectID > 0 {
				tq.Where(trace.ProjectIDEQ(projectID))
			}
			rows, err := tq.All(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("query thread traces: %w", err)
			}
			for _, t := range rows {
				traceThreadMap[t.ID] = t.ThreadID
				tracesByThread[t.ThreadID] = append(tracesByThread[t.ThreadID], t.ID)
			}
		}

		regularThreads := make([]int, 0, len(allThreadIDs))
		crossThreads := make([]intCutoff, 0)
		for _, thID := range allThreadIDs {
			cutoff := threadCutoffs[thID]
			if !cutoff.Before(windowStart) {
				regularThreads = append(regularThreads, thID)
				continue
			}
			crossThreads = append(crossThreads, intCutoff{id: thID, cutoff: cutoff})
		}
		slices.SortFunc(crossThreads, func(a, b intCutoff) int {
			if c := a.cutoff.Compare(b.cutoff); c != 0 {
				return c
			}
			return cmp.Compare(a.id, b.id)
		})
		for _, chunk := range lo.Chunk(crossThreads, cacheRetentionBatchSize) {
			chunkCutoff := chunk[0].cutoff
			thBatch := make([]int, len(chunk))
			chunkTraces := make([]int, 0)
			for i, item := range chunk {
				thBatch[i] = item.id
				chunkTraces = append(chunkTraces, tracesByThread[item.id]...)
			}
			midReqs, err := s.querySessionWindowRangeBatch(ctx, projectID, chunkCutoff, windowStart, allowedModels, sessionKindThread, nil, thBatch, chunkTraces, nil)
			if err != nil {
				return nil, nil, err
			}
			extraReqs = append(extraReqs, midReqs...)
			ids, err := s.queryPriorIDsByRoutingThread(ctx, projectID, chunkCutoff, allowedModels, thBatch)
			if err != nil {
				return nil, nil, err
			}
			for _, id := range ids {
				priorIDSet[id] = struct{}{}
			}
			for _, traceChunk := range lo.Chunk(chunkTraces, cacheRetentionBatchSize) {
				ids, err := s.queryPriorIDsByTraceThread(ctx, projectID, chunkCutoff, allowedModels, traceChunk)
				if err != nil {
					return nil, nil, err
				}
				for _, id := range ids {
					priorIDSet[id] = struct{}{}
				}
			}
		}

		for _, chunk := range lo.Chunk(regularThreads, cacheRetentionBatchSize) {
			// Match routing_thread_id directly without joining traces.
			ids, err := s.queryPriorIDsByRoutingThread(ctx, projectID, windowStart, allowedModels, chunk)
			if err != nil {
				return nil, nil, err
			}
			for _, id := range ids {
				priorIDSet[id] = struct{}{}
			}

			// Match legacy/null routing_thread_id rows via chunked trace IDs belonging to these threads.
			chunkTraces := make([]int, 0)
			for _, thID := range chunk {
				chunkTraces = append(chunkTraces, tracesByThread[thID]...)
			}
			for _, traceChunk := range lo.Chunk(chunkTraces, cacheRetentionBatchSize) {
				ids, err := s.queryPriorIDsByTraceThread(ctx, projectID, windowStart, allowedModels, traceChunk)
				if err != nil {
					return nil, nil, err
				}
				for _, id := range ids {
					priorIDSet[id] = struct{}{}
				}
			}
		}
	}

	// 3. Standalone trace predecessors
	regularTraces := make([]int, 0, len(standaloneTraceCutoffs))
	crossTraces := make([]intCutoff, 0)
	for trID, cutoff := range standaloneTraceCutoffs {
		if !cutoff.Before(windowStart) {
			regularTraces = append(regularTraces, trID)
			continue
		}
		crossTraces = append(crossTraces, intCutoff{id: trID, cutoff: cutoff})
	}
	slices.SortFunc(crossTraces, func(a, b intCutoff) int {
		if c := a.cutoff.Compare(b.cutoff); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, chunk := range lo.Chunk(crossTraces, cacheRetentionBatchSize) {
		chunkCutoff := chunk[0].cutoff
		trBatch := make([]int, len(chunk))
		for i, item := range chunk {
			trBatch[i] = item.id
		}
		midReqs, err := s.querySessionWindowRangeBatch(ctx, projectID, chunkCutoff, windowStart, allowedModels, sessionKindTrace, nil, nil, nil, trBatch)
		if err != nil {
			return nil, nil, err
		}
		extraReqs = append(extraReqs, midReqs...)
		ids, err := s.queryPriorIDsByTrace(ctx, projectID, chunkCutoff, allowedModels, trBatch)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range ids {
			priorIDSet[id] = struct{}{}
		}
	}
	slices.Sort(regularTraces)
	for _, chunk := range lo.Chunk(regularTraces, cacheRetentionBatchSize) {
		ids, err := s.queryPriorIDsByTrace(ctx, projectID, windowStart, allowedModels, chunk)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range ids {
			priorIDSet[id] = struct{}{}
		}
	}

	priorReqs := make([]*ent.Request, 0, len(priorIDSet)+len(extraReqs))
	if len(priorIDSet) > 0 {
		priorIDs := lo.Keys(priorIDSet)
		slices.Sort(priorIDs)
		loaded, err := s.loadRequestsByIDs(ctx, projectID, priorIDs)
		if err != nil {
			return nil, nil, fmt.Errorf("load prior predecessor requests: %w", err)
		}
		priorReqs = append(priorReqs, loaded...)
	}
	priorReqs = append(priorReqs, extraReqs...)

	missingTraces := make([]int, 0)
	for _, r := range priorReqs {
		if r.TraceID > 0 {
			if _, ok := traceThreadMap[r.TraceID]; !ok {
				missingTraces = append(missingTraces, r.TraceID)
			}
		}
	}
	if len(missingTraces) > 0 {
		extra, err := s.loadTraceThreads(ctx, projectID, missingTraces)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(traceThreadMap, extra)
	}

	return priorReqs, traceThreadMap, nil
}

func (s *ChannelCacheRetentionService) queryPriorIDsByClientSession(
	ctx context.Context,
	projectID int,
	cutoff time.Time,
	allowedModels []string,
	sessions []string,
) ([]int, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	return s.scanRankedPriorRequestIDs(ctx, allowedModels, func(d *sql.DialectBuilder, r, e *sql.SelectTable) (*sql.Selector, string) {
		args := make([]any, len(sessions))
		for i, v := range sessions {
			args[i] = v
		}
		sel := d.Select(r.C(request.FieldID)).From(r).
			Join(e).OnP(adoptedExecutionJoinPredicate(d, r, e)).
			Where(sql.And(
				basePriorRequestPredicate(r, e, projectID, cutoff),
				executionUpstreamActiveSQL(r, e),
				sql.NotNull(r.C(request.FieldClientSessionID)),
				sql.In("TRIM("+r.C(request.FieldClientSessionID)+")", args...),
			))
		sessionExpr := "TRIM(" + r.C(request.FieldClientSessionID) + ")"
		return sel, sessionExpr
	})
}

func (s *ChannelCacheRetentionService) queryPriorIDsByRoutingThread(
	ctx context.Context,
	projectID int,
	cutoff time.Time,
	allowedModels []string,
	threadIDs []int,
) ([]int, error) {
	if len(threadIDs) == 0 {
		return nil, nil
	}
	return s.scanRankedPriorRequestIDs(ctx, allowedModels, func(d *sql.DialectBuilder, r, e *sql.SelectTable) (*sql.Selector, string) {
		sel := d.Select(r.C(request.FieldID)).From(r).
			Join(e).OnP(adoptedExecutionJoinPredicate(d, r, e)).
			Where(sql.And(
				basePriorRequestPredicate(r, e, projectID, cutoff),
				executionUpstreamActiveSQL(r, e),
				sql.Or(sql.IsNull(r.C(request.FieldClientSessionID)), sql.ExprP("TRIM("+r.C(request.FieldClientSessionID)+") = ''")),
				sql.InInts(r.C(request.FieldRoutingThreadID), threadIDs...),
			))
		return sel, r.C(request.FieldRoutingThreadID)
	})
}

func (s *ChannelCacheRetentionService) queryPriorIDsByTraceThread(
	ctx context.Context,
	projectID int,
	cutoff time.Time,
	allowedModels []string,
	threadTraceIDs []int,
) ([]int, error) {
	if len(threadTraceIDs) == 0 {
		return nil, nil
	}
	return s.scanRankedPriorRequestIDs(ctx, allowedModels, func(d *sql.DialectBuilder, r, e *sql.SelectTable) (*sql.Selector, string) {
		t := sql.Table(trace.Table).As("pt")
		t.SetDialect(r.Dialect())
		sel := d.Select(r.C(request.FieldID)).From(r).
			LeftJoin(t).On(r.C(request.FieldTraceID), t.C(trace.FieldID)).
			Join(e).OnP(adoptedExecutionJoinPredicate(d, r, e)).
			Where(sql.And(
				basePriorRequestPredicate(r, e, projectID, cutoff),
				executionUpstreamActiveSQL(r, e),
				sql.Or(sql.IsNull(r.C(request.FieldClientSessionID)), sql.ExprP("TRIM("+r.C(request.FieldClientSessionID)+") = ''")),
				sql.IsNull(r.C(request.FieldRoutingThreadID)),
				sql.InInts(r.C(request.FieldTraceID), threadTraceIDs...),
			))
		threadExpr := "COALESCE(" + t.C(trace.FieldThreadID) + ", 0)"
		return sel, threadExpr
	})
}

func (s *ChannelCacheRetentionService) queryPriorIDsByTrace(
	ctx context.Context,
	projectID int,
	cutoff time.Time,
	allowedModels []string,
	traceIDs []int,
) ([]int, error) {
	if len(traceIDs) == 0 {
		return nil, nil
	}
	return s.scanRankedPriorRequestIDs(ctx, allowedModels, func(d *sql.DialectBuilder, r, e *sql.SelectTable) (*sql.Selector, string) {
		t := sql.Table(trace.Table).As("pt")
		t.SetDialect(r.Dialect())
		sel := d.Select(r.C(request.FieldID)).From(r).
			LeftJoin(t).On(r.C(request.FieldTraceID), t.C(trace.FieldID)).
			Join(e).OnP(adoptedExecutionJoinPredicate(d, r, e)).
			Where(sql.And(
				basePriorRequestPredicate(r, e, projectID, cutoff),
				executionUpstreamActiveSQL(r, e),
				sql.Or(sql.IsNull(r.C(request.FieldClientSessionID)), sql.ExprP("TRIM("+r.C(request.FieldClientSessionID)+") = ''")),
				sql.Or(sql.IsNull(r.C(request.FieldRoutingThreadID)), sql.LTE(r.C(request.FieldRoutingThreadID), 0)),
				sql.InInts(r.C(request.FieldTraceID), traceIDs...),
				sql.Or(
					sql.EQ(r.C(request.FieldRoutingThreadID), 0),
					sql.IsNull(t.C(trace.FieldThreadID)),
					sql.LTE(t.C(trace.FieldThreadID), 0),
				),
			))
		return sel, r.C(request.FieldTraceID)
	})
}

func (s *ChannelCacheRetentionService) scanRankedPriorRequestIDs(
	ctx context.Context,
	allowedModels []string,
	buildBase func(d *sql.DialectBuilder, r, e *sql.SelectTable) (*sql.Selector, string),
) ([]int, error) {
	modelChunks := lo.Chunk(allowedModels, cacheRetentionBatchSize)
	if len(modelChunks) == 0 {
		modelChunks = [][]string{nil}
	}

	idSet := make(map[int]struct{})
	for _, mChunk := range modelChunks {
		var rows []struct {
			ID int `json:"id"`
		}
		err := s.client.Request.Query().Modify(func(q *sql.Selector) {
			d := sql.Dialect(q.Dialect())
			r := sql.Table(request.Table).As("pr")
			e := sql.Table(requestexecution.Table).As("pe")
			r.SetDialect(q.Dialect())
			e.SetDialect(q.Dialect())

			inner, sessionExpr := buildBase(d, r, e)
			if len(mChunk) > 0 {
				args := make([]any, len(mChunk))
				for i, m := range mChunk {
					args[i] = m
				}
				inner.Where(sql.In("TRIM("+e.C(requestexecution.FieldModelID)+")", args...))
			}

			partitionBy := strings.Join([]string{
				r.C(request.FieldProjectID),
				r.C(request.FieldSource),
				"COALESCE(" + r.C(request.FieldAPIKeyID) + ", 0)",
				"COALESCE(" + r.C(request.FieldUserID) + ", 0)",
				sessionExpr,
				"TRIM(" + e.C(requestexecution.FieldModelID) + ")",
			}, ", ")
			inner.AppendSelectExprAs(
				sql.Expr("ROW_NUMBER() OVER (PARTITION BY "+partitionBy+" ORDER BY "+e.C(requestexecution.FieldCreatedAt)+" DESC, "+e.C(requestexecution.FieldID)+" DESC, "+r.C(request.FieldID)+" DESC)"),
				"rn",
			)

			ranked := sql.Table("prior_ranked")
			ranked.SetDialect(q.Dialect())
			q.Prefix(sql.With("prior_ranked").As(inner)).
				Select(ranked.C("id")).
				From(ranked).
				Where(sql.EQ(ranked.C("rn"), 1))
		}).Scan(ctx, &rows)
		if err != nil {
			return nil, fmt.Errorf("query cross-window predecessors: %w", err)
		}
		for _, row := range rows {
			idSet[row.ID] = struct{}{}
		}
	}

	ids := lo.Keys(idSet)
	slices.Sort(ids)
	return ids, nil
}

func basePriorRequestPredicate(r, e *sql.SelectTable, projectID int, cutoff time.Time) *sql.Predicate {
	preds := []*sql.Predicate{
		sql.LT(e.C(requestexecution.FieldCreatedAt), cutoff),
		RequestSessionFinished(r),
		sql.In(r.C(request.FieldSource), request.SourceAPI, request.SourcePlayground),
	}
	if projectID > 0 {
		preds = append(preds, sql.EQ(r.C(request.FieldProjectID), projectID))
	}
	return sql.And(preds...)
}

func adoptedExecutionJoinPredicate(d *sql.DialectBuilder, r, e *sql.SelectTable) *sql.Predicate {
	// Mirror resolveTurnExecution priority:
	// 1. Explicit result_execution_id
	// 2. Unique non-abandoned legacy completed winner matching request outcome & channel
	// 3. Latest upstream-active execution matching request channel
	// 4. Latest upstream-active execution on any channel (preserves earlier real dispatch if last channel was unsent)
	winner := sql.Table(requestexecution.Table).As("pe_win")
	winner.SetDialect(r.Dialect())
	deliveryStage := sqljson.Path("stage")
	outcomeMatches := sql.Or(
		sql.And(sqljson.ValueEQ(r.C(request.FieldFailure), "delivery", deliveryStage), sql.EQ(winner.C(requestexecution.FieldStatus), requestexecution.StatusCompleted)),
		sql.And(
			sql.Or(sql.IsNull(r.C(request.FieldFailure)), sql.Not(sqljson.HasKey(r.C(request.FieldFailure), deliveryStage)), sqljson.ValueNEQ(r.C(request.FieldFailure), "delivery", deliveryStage)),
			sql.ColumnsEQ(winner.C(requestexecution.FieldStatus), r.C(request.FieldStatus)),
		),
	)
	uniqueWinnerSub := d.Select(sql.Min(winner.C(requestexecution.FieldID))).From(winner).Where(sql.And(
		sql.ColumnsEQ(winner.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
		sql.ColumnsEQ(winner.C(requestexecution.FieldProjectID), r.C(request.FieldProjectID)),
		executionUpstreamActiveSQL(r, winner),
		sql.EQ(winner.C(requestexecution.FieldStatus), requestexecution.StatusCompleted),
		outcomeMatches,
		sql.Or(
			sql.IsNull(winner.C(requestexecution.FieldRetryDecision)),
			sql.NotIn(winner.C(requestexecution.FieldRetryDecision), "same_channel", "next_address", "next_model", "next_channel", "hedge_lost"),
		),
		sql.Or(
			sql.IsNull(r.C(request.FieldChannelID)),
			sql.LTE(r.C(request.FieldChannelID), 0),
			sql.ColumnsEQ(winner.C(requestexecution.FieldChannelID), r.C(request.FieldChannelID)),
		),
	)).Having(sql.EQ(sql.Count("*"), 1))

	latestCh := sql.Table(requestexecution.Table).As("pe_latest_ch")
	latestCh.SetDialect(r.Dialect())
	latestChSub := d.Select(sql.Max(latestCh.C(requestexecution.FieldID))).From(latestCh).Where(sql.And(
		sql.ColumnsEQ(latestCh.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
		sql.ColumnsEQ(latestCh.C(requestexecution.FieldProjectID), r.C(request.FieldProjectID)),
		executionUpstreamActiveSQL(r, latestCh),
		sql.Or(
			sql.IsNull(r.C(request.FieldChannelID)),
			sql.LTE(r.C(request.FieldChannelID), 0),
			sql.ColumnsEQ(latestCh.C(requestexecution.FieldChannelID), r.C(request.FieldChannelID)),
		),
	))

	latestAny := sql.Table(requestexecution.Table).As("pe_latest_any")
	latestAny.SetDialect(r.Dialect())
	latestAnySub := d.Select(sql.Max(latestAny.C(requestexecution.FieldID))).From(latestAny).Where(sql.And(
		sql.ColumnsEQ(latestAny.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
		sql.ColumnsEQ(latestAny.C(requestexecution.FieldProjectID), r.C(request.FieldProjectID)),
		executionUpstreamActiveSQL(r, latestAny),
	))

	return sql.And(
		sql.ColumnsEQ(e.C(requestexecution.FieldRequestID), r.C(request.FieldID)),
		sql.ColumnsEQ(e.C(requestexecution.FieldProjectID), r.C(request.FieldProjectID)),
		sql.P(func(b *sql.Builder) {
			b.Ident(e.C(requestexecution.FieldID)).
				WriteString(" = COALESCE(").
				Ident(r.C(request.FieldResultExecutionID)).
				WriteString(", (").
				Join(uniqueWinnerSub).
				WriteString("), (").
				Join(latestChSub).
				WriteString("), (").
				Join(latestAnySub).
				WriteString("))")
		}),
	)
}

func executionUpstreamActiveSQL(reqTable, execTable *sql.SelectTable) *sql.Predicate {
	dispatchPath := sqljson.Path("dispatch")
	confirmedUnsentPath := sqljson.Path("confirmed_unsent")
	noDispatch := sql.Or(
		sql.IsNull(execTable.C(requestexecution.FieldSelection)),
		sql.Not(sqljson.HasKey(execTable.C(requestexecution.FieldSelection), dispatchPath)),
		sqljson.ValueEQ(execTable.C(requestexecution.FieldSelection), "", dispatchPath),
	)
	notConfirmedUnsent := sql.Or(
		sql.IsNull(execTable.C(requestexecution.FieldFailure)),
		sql.Not(sqljson.HasKey(execTable.C(requestexecution.FieldFailure), confirmedUnsentPath)),
		sql.Not(sqljson.ValueEQ(execTable.C(requestexecution.FieldFailure), true, confirmedUnsentPath)),
	)
	reqNotConfirmedUnsent := sql.Or(
		sql.IsNull(reqTable.C(request.FieldBillingDispatched)),
		sql.EQ(reqTable.C(request.FieldBillingDispatched), true),
	)
	return sql.And(
		sql.GT(execTable.C(requestexecution.FieldChannelID), 0),
		sql.Or(
			sql.EQ(execTable.C(requestexecution.FieldStatus), requestexecution.StatusCompleted),
			sql.EQ(execTable.C(requestexecution.FieldBillingDispatched), true),
			sqljson.ValueEQ(execTable.C(requestexecution.FieldSelection), objects.RequestExecutionDispatchStarted, dispatchPath),
			sql.And(noDispatch, notConfirmedUnsent, reqNotConfirmedUnsent),
		),
	)
}

func (s *ChannelCacheRetentionService) loadTraceThreads(ctx context.Context, projectID int, traceIDs []int) (map[int]int, error) {
	result := make(map[int]int, len(traceIDs))
	if len(traceIDs) == 0 {
		return result, nil
	}
	for _, chunk := range lo.Chunk(traceIDs, cacheRetentionBatchSize) {
		q := s.client.Trace.Query().
			Select(trace.FieldID, trace.FieldThreadID).
			Where(trace.IDIn(chunk...))
		if projectID > 0 {
			q.Where(trace.ProjectIDEQ(projectID))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return nil, fmt.Errorf("load trace threads: %w", err)
		}
		for _, t := range rows {
			result[t.ID] = t.ThreadID
		}
	}
	return result, nil
}

func (s *ChannelCacheRetentionService) loadExecutionsByRequest(ctx context.Context, projectID int, reqIDs []int) (map[int][]*ent.RequestExecution, error) {
	byReq := make(map[int][]*ent.RequestExecution, len(reqIDs))
	for _, chunk := range lo.Chunk(reqIDs, cacheRetentionBatchSize) {
		q := s.client.RequestExecution.Query().
			Select(
				requestexecution.FieldID,
				requestexecution.FieldProjectID,
				requestexecution.FieldRequestID,
				requestexecution.FieldChannelID,
				requestexecution.FieldModelID,
				requestexecution.FieldStatus,
				requestexecution.FieldRetryDecision,
				requestexecution.FieldCreatedAt,
				requestexecution.FieldMetricsLatencyMs,
				requestexecution.FieldBillingDispatched,
				requestexecution.FieldSelection,
				requestexecution.FieldFailure,
			).
			Where(requestexecution.RequestIDIn(chunk...))
		if projectID > 0 {
			q.Where(requestexecution.ProjectIDEQ(projectID))
		}
		rows, err := q.Order(ent.Asc(requestexecution.FieldID)).All(ctx)
		if err != nil {
			return nil, fmt.Errorf("load request executions: %w", err)
		}
		for _, e := range rows {
			byReq[e.RequestID] = append(byReq[e.RequestID], e)
		}
	}
	return byReq, nil
}

func (s *ChannelCacheRetentionService) loadUsageLogsByRequest(ctx context.Context, projectID int, reqIDs []int) (map[int][]*ent.UsageLog, error) {
	byReq := make(map[int][]*ent.UsageLog, len(reqIDs))
	for _, chunk := range lo.Chunk(reqIDs, cacheRetentionBatchSize) {
		q := s.client.UsageLog.Query().
			Select(
				usagelog.FieldID,
				usagelog.FieldRequestID,
				usagelog.FieldExecutionID,
				usagelog.FieldProjectID,
				usagelog.FieldChannelID,
				usagelog.FieldModelID,
				usagelog.FieldPromptTokens,
				usagelog.FieldPromptCachedTokens,
				usagelog.FieldPromptCachedTokensReported,
				usagelog.FieldCreatedAt,
			).
			Where(usagelog.RequestIDIn(chunk...))
		if projectID > 0 {
			q.Where(usagelog.ProjectIDEQ(projectID))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return nil, fmt.Errorf("load request usage logs: %w", err)
		}
		for _, u := range rows {
			byReq[u.RequestID] = append(byReq[u.RequestID], u)
		}
	}
	return byReq, nil
}

func (s *ChannelCacheRetentionService) loadChannelMetadata(
	ctx context.Context,
	projectID int,
	channelIDs []int,
	snapshotNames map[int]string,
) (map[int]channelMetadataView, error) {
	meta := make(map[int]channelMetadataView, len(channelIDs))
	if len(channelIDs) == 0 {
		return meta, nil
	}

	skipCtx := schematype.SkipSoftDelete(ctx)
	found := make(map[int]struct{}, len(channelIDs))
	for _, chunk := range lo.Chunk(channelIDs, cacheRetentionBatchSize) {
		channels, err := s.client.Channel.Query().
			Select(
				channel.FieldID,
				channel.FieldName,
				channel.FieldType,
				channel.FieldStatus,
				channel.FieldTags,
				channel.FieldWebsiteURL,
				channel.FieldDeletedAt,
			).
			Where(channel.IDIn(chunk...)).
			All(skipCtx)
		if err != nil {
			return nil, fmt.Errorf("load channel metadata: %w", err)
		}
		for _, ch := range channels {
			found[ch.ID] = struct{}{}
			var name *string
			if ch.Name != "" {
				n := ch.Name
				name = &n
			}
			chType := string(ch.Type)
			chStatus := string(ch.Status)
			tags := ch.Tags
			if tags == nil {
				tags = []string{}
			}
			meta[ch.ID] = channelMetadataView{
				name:        name,
				channelType: &chType,
				status:      &chStatus,
				deleted:     ch.DeletedAt != 0,
				tags:        tags,
				websiteHost: normalizeWebsiteHost(ch.WebsiteURL),
			}
		}
	}

	// Hard-deleted channels absent from channels table: resolve latest name snapshot strictly
	// within the authorized project scope without scanning full execution history.
	resolvedNames := make(map[int]string, len(snapshotNames))
	maps.Copy(resolvedNames, snapshotNames)

	missingIDs := make([]int, 0)
	for _, id := range channelIDs {
		if _, ok := found[id]; !ok {
			if _, hasSnap := resolvedNames[id]; !hasSnap {
				missingIDs = append(missingIDs, id)
			}
		}
	}
	if len(missingIDs) > 0 {
		latestExecIDs := make([]int, 0, len(missingIDs))
		for _, chunk := range lo.Chunk(missingIDs, cacheRetentionBatchSize) {
			var rows []struct {
				MaxID int `json:"max_id"`
			}
			q := s.client.RequestExecution.Query().
				Where(
					requestexecution.ChannelIDIn(chunk...),
					requestexecution.SelectionNotNil(),
				)
			if projectID > 0 {
				q.Where(requestexecution.ProjectIDEQ(projectID))
			}
			err := q.Modify(func(sel *sql.Selector) {
				namePath := sqljson.Path("channel_name")
				sel.Where(sql.And(
					sqljson.HasKey(sel.C(requestexecution.FieldSelection), namePath),
					sqljson.ValueNEQ(sel.C(requestexecution.FieldSelection), "", namePath),
				))
				sel.Select(sql.As(sql.Max(sel.C(requestexecution.FieldID)), "max_id")).
					GroupBy(sel.C(requestexecution.FieldChannelID))
			}).Scan(ctx, &rows)
			if err != nil {
				return nil, fmt.Errorf("query deleted channel snapshot IDs: %w", err)
			}
			for _, row := range rows {
				if row.MaxID > 0 {
					latestExecIDs = append(latestExecIDs, row.MaxID)
				}
			}
		}

		for _, chunk := range lo.Chunk(latestExecIDs, cacheRetentionBatchSize) {
			q := s.client.RequestExecution.Query().
				Select(requestexecution.FieldChannelID, requestexecution.FieldSelection).
				Where(requestexecution.IDIn(chunk...))
			if projectID > 0 {
				q.Where(requestexecution.ProjectIDEQ(projectID))
			}
			execs, err := q.All(ctx)
			if err != nil {
				return nil, fmt.Errorf("load deleted channel snapshot metadata: %w", err)
			}
			for _, e := range execs {
				if e.Selection != nil && e.Selection.ChannelName != "" {
					resolvedNames[e.ChannelID] = e.Selection.ChannelName
				}
			}
		}
	}

	for _, id := range channelIDs {
		if _, ok := found[id]; ok {
			continue
		}
		var name *string
		if snapName := resolvedNames[id]; snapName != "" {
			n := snapName
			name = &n
		}
		meta[id] = channelMetadataView{
			name:        name,
			channelType: nil,
			status:      nil,
			deleted:     true,
			tags:        []string{},
			websiteHost: nil,
		}
	}

	return meta, nil
}
