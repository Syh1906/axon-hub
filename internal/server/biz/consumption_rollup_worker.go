package biz

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
	"go.uber.org/zap"

	entsql "entgo.io/ent/dialect/sql"
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollup"
	"github.com/looplj/axonhub/internal/ent/consumptionrollupday"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/log"
)

const (
	consumptionRollupInterval  = 30 * time.Second
	consumptionRollupRetry     = time.Second
	consumptionRollupRetention = 30 * 24 * time.Hour
)

type consumptionRollupScheduler struct {
	nextDefaults  time.Time
	projectCursor int
	configuration string
	plans         *lru.Cache[int, *consumptionRollupPlan]
}

type consumptionRollupPlan struct {
	revision  string
	refreshAt time.Time
	total     int
	ready     int
	pending   []*ent.ConsumptionSnapshot
}

func newConsumptionRollupScheduler() *consumptionRollupScheduler {
	plans, _ := lru.New[int, *consumptionRollupPlan](8)
	return &consumptionRollupScheduler{plans: plans}
}

// Registered scopes survive disconnected viewers. Only this scheduled path
// discovers history; request handlers register a bounded canonical scope.
func (s *ConsumptionService) refreshConsumptionRollups(ctx context.Context) error {
	if s.config.PauseRollupMaintenance {
		return nil
	}
	if !s.worker.TryLock() {
		return nil
	}
	defer s.worker.Unlock()
	stats := s.primaryPoolStats()
	limit := consumptionWorkerLimit(s.client.Driver().Dialect(), 1, stats, stats)
	limit = s.foreground.limit(limit, time.Now(), runtime.GOMAXPROCS(0))
	if limit == 0 {
		return nil
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	_, err := authz.RunAsHost(ctx, s.client, "consumption-rollup-maintenance", func(ctx context.Context) (struct{}, error) {
		ctx = contexts.WithPrimaryRead(ctx)
		settings, err := s.system.GeneralSettings(ctx)
		if err != nil {
			return struct{}{}, err
		}
		now := time.Now().UTC()
		zone := s.system.TimeLocation(ctx).String()
		if err := s.registerConsumptionRollupDefaults(ctx, zone, settings.CurrencyCode, now); err != nil {
			return struct{}{}, err
		}
		token := uuid.NewString()
		scope, err := s.claimConsumptionRollup(ctx, now, token, limit)
		if err != nil || scope == nil {
			return struct{}{}, err
		}
		scope.LeaseToken = token
		started := time.Now()
		runErr := s.refreshConsumptionRollup(ctx, scope, token, zone, settings.CurrencyCode, now)
		// A canceled task releases ownership without throwing away committed hours
		// or cooling down a scope for a business failure that never happened.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cleanupCancel()
		next := time.Now().UTC().Add(consumptionRollupRetry)
		if runErr != nil && ctx.Err() == nil {
			next = time.Now().UTC().Add(consumptionRollupInterval)
		}
		var releaseErr error
		if scope.LeaseToken == token {
			_, releaseErr = s.client.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseTokenEQ(token)).
				SetLeaseToken("").SetLeaseUntil(time.Unix(1, 0).UTC()).SetNextCheck(next).Save(cleanupCtx)
		}
		log.Debug(cleanupCtx, "maintain consumption rollup", zap.Int("scope_id", scope.ID), zap.Int("project_id", scope.ProjectID), zap.String("dimension", scope.Dimension), zap.Duration("elapsed", time.Since(started)), log.Cause(runErr))
		if ctx.Err() != nil && parent.Err() == nil && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, sql.ErrTxDone)) {
			runErr = nil
		}
		return struct{}{}, errors.Join(runErr, releaseErr)
	})
	return err
}

func (s *ConsumptionService) registerConsumptionRollupDefaults(ctx context.Context, zone, currency string, now time.Time) error {
	configuration := zone + ":" + currency
	if s.rollups.configuration != configuration {
		s.rollups.configuration = configuration
		s.rollups.projectCursor = 0
		s.rollups.nextDefaults = time.Time{}
		s.rollups.plans.Purge()
	}
	if now.Before(s.rollups.nextDefaults) {
		return nil
	}
	channel := ConsumptionFilter{Dimension: ConsumptionDimensionChannel, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll}
	if _, err := ensureConsumptionRollup(ctx, s.client, 0, channel, zone, currency, now); err != nil {
		return err
	}
	input := ConsumptionFilter{Dimension: ConsumptionDimensionAPIKeyGroup, Metric: ConsumptionMetricCost, Period: ConsumptionPeriodAll, OmitPerformance: true}
	projects, err := s.client.Project.Query().Where(project.StatusEQ(project.StatusActive), project.IDGT(s.rollups.projectCursor)).Order(ent.Asc(project.FieldID)).Limit(consumptionSlicePageDays).IDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range projects {
		if _, err := ensureConsumptionRollup(ctx, s.client, id, input, zone, currency, now); err != nil {
			return err
		}
		s.rollups.projectCursor = id
	}
	if len(projects) < consumptionSlicePageDays {
		s.rollups.projectCursor = 0
	}
	s.rollups.nextDefaults = now.Add(time.Minute)
	return nil
}

func (s *ConsumptionService) claimConsumptionRollup(ctx context.Context, now time.Time, token string, limit int) (*ent.ConsumptionRollup, error) {
	due, err := s.client.ConsumptionRollup.Query().Where(consumptionrollup.NextCheckLTE(now), consumptionrollup.LeaseUntilLTE(now)).Exist(ctx)
	if err != nil || !due {
		return nil, err
	}
	opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	shared := s.client.Driver().Dialect() != dialect.SQLite
	if !shared {
		opts = &sql.TxOptions{}
	}
	tx, err := s.client.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if shared {
		_, err = tx.ConsumptionRollup.Query().Order(ent.Asc(consumptionrollup.FieldID)).Limit(1).
			Modify(func(q *entsql.Selector) { q.Select(q.C(consumptionrollup.FieldID)).ForUpdate() }).Int(ctx)
		if ent.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	running, err := tx.ConsumptionRollup.Query().Where(consumptionrollup.LeaseUntilGT(now)).Count(ctx)
	if err != nil || running >= limit {
		return nil, err
	}
	scope, err := tx.ConsumptionRollup.Query().Where(consumptionrollup.NextCheckLTE(now), consumptionrollup.LeaseUntilLTE(now)).
		Order(ent.Asc(consumptionrollup.FieldNextCheck), ent.Asc(consumptionrollup.FieldID)).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	count, err := tx.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseUntilLTE(now), consumptionrollup.NextCheckLTE(now)).
		SetLeaseToken(token).SetLeaseUntil(now.Add(time.Minute)).Save(ctx)
	if err != nil || count == 0 {
		return nil, err
	}
	return scope, tx.Commit()
}

func consumptionRollupFilter(scope *ent.ConsumptionRollup) ConsumptionFilter {
	return ConsumptionFilter{Dimension: ConsumptionDimension(scope.Dimension), Metric: ConsumptionMetric(scope.Metric), OmitPerformance: scope.OmitPerformance, GroupRef: scope.GroupRef, Period: ConsumptionPeriodAll, revisionsOnly: true}
}

func (s *ConsumptionService) refreshConsumptionRollup(ctx context.Context, scope *ent.ConsumptionRollup, token, zone, currency string, now time.Time) error {
	input := consumptionRollupFilter(scope)
	key, err := consumptionRollupKey(scope.ProjectID, input, zone, currency)
	if err != nil {
		return err
	}
	if scope.Key != key {
		// A rolling-upgrade peer may still publish this formula. Its key alone
		// cannot establish that the ledger it ranks has expired.
		if !scope.LastRequestedAt.After(now.Add(-consumptionRollupRetention)) {
			if retired, err := s.retireEmptyConsumptionRollup(ctx, scope, token); retired || err != nil {
				return err
			}
		}
		return s.client.ConsumptionRollup.UpdateOneID(scope.ID).Where(consumptionrollup.LeaseTokenEQ(token)).
			SetNextCheck(now.Add(time.Hour)).SetLeaseToken("").SetLeaseUntil(time.Unix(1, 0).UTC()).Exec(ctx)
	}
	keep, err := s.keepConsumptionRollup(ctx, scope, input, now)
	if err != nil {
		return err
	}
	if !keep {
		if retired, err := s.retireEmptyConsumptionRollup(ctx, scope, token); retired || err != nil {
			return err
		}
	}
	location, err := time.LoadLocation(scope.Timezone)
	if err != nil {
		return err
	}
	plan, cached := s.rollups.plans.Get(scope.ID)
	if (!cached || plan.revision != scope.Revision) && scope.Revision != "" {
		// A published scope usually needs only a freshness check. Reuse that
		// transaction's pending plan instead of scanning unchanged history twice.
		plan, err = s.checkAndPublishConsumptionRollup(ctx, scope, token, input, location, now, now)
		if err != nil || plan == nil {
			return err
		}
		s.rollups.plans.Add(scope.ID, plan)
		cached = true
	}
	if !cached || plan.revision != scope.Revision {
		dates, err := s.consumptionRollupDates(ctx, s.client, scope, location, now)
		if err != nil {
			return err
		}
		jobs, err := requestConsumptionRollupDays(ctx, s.client, scope, input, dates, now)
		if err != nil {
			return err
		}
		ready, pending := consumptionRollupCoverage(jobs, now, now)
		plan = &consumptionRollupPlan{revision: scope.Revision, refreshAt: now, total: len(dates), ready: ready, pending: pending}
		s.rollups.plans.Add(scope.ID, plan)
		if len(plan.pending) > 0 {
			if err := updateConsumptionRollupProgress(ctx, s.client, scope, token, plan.ready, plan.total); err != nil {
				return err
			}
		}
	}
	if len(plan.pending) > 0 {
		log.Debug(ctx, "backfill consumption rollup", zap.Int("scope_id", scope.ID), zap.Int("ready_days", plan.ready), zap.Int("total_days", plan.total), zap.Time("first_pending", plan.pending[0].RangeStart), zap.String("reason", consumptionRollupBackfillReason(plan.pending[0])), zap.Int("formula_version", consumptionVersion(input)), zap.Bool("initial_build", scope.Revision == ""))
		// Four dates per turn bounds both one scope's ownership and foreground
		// starvation; completed hours remain durable when the 25s budget expires.
		batch := plan.pending[:min(4, len(plan.pending))]
		keys, ids := make([]string, len(batch)), make([]int, len(batch))
		for i, job := range batch {
			keys[i], ids[i] = job.CacheKey, job.ID
		}
		previous := s.primaryPoolStats()
		for range batch {
			stats := s.primaryPoolStats()
			if consumptionWorkerLimit(s.client.Driver().Dialect(), 1, previous, stats) == 0 {
				break
			}
			previous = stats
			if s.foreground.yieldUntil.Load() > time.Now().UnixNano() {
				break
			}
			filled, err := s.fillConsumptionDateJobs(ctx, 1, keys)
			if err != nil {
				return err
			}
			if !filled {
				break
			}
		}
		checked, err := s.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.IDIn(ids...)).Select(consumptionsnapshot.FieldID, consumptionsnapshot.FieldRangeEnd, consumptionsnapshot.FieldGeneratedAt, consumptionsnapshot.FieldSourceVersion, consumptionsnapshot.FieldSnapshotVersion, consumptionsnapshot.FieldPending).All(ctx)
		if err != nil {
			return err
		}
		completed := make(map[int]bool, len(checked))
		for _, job := range checked {
			completed[job.ID] = consumptionRollupDayReady(job, plan.refreshAt, time.Now().UTC())
		}
		pending := plan.pending[:0]
		for _, job := range plan.pending {
			if completed[job.ID] {
				plan.ready++
			} else {
				pending = append(pending, job)
			}
		}
		plan.pending = pending
	}
	if len(plan.pending) > 0 {
		return updateConsumptionRollupProgress(ctx, s.client, scope, token, plan.ready, plan.total)
	}
	s.rollups.plans.Remove(scope.ID)
	return s.publishConsumptionRollup(ctx, scope, token, input, location, now, plan.refreshAt)
}

func updateConsumptionRollupProgress(ctx context.Context, client *ent.Client, scope *ent.ConsumptionRollup, token string, ready, total int) error {
	if scope.ReadyDays == ready && scope.TotalDays == total {
		return nil
	}
	count, err := client.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseTokenEQ(token), consumptionrollup.RevisionEQ(scope.Revision)).SetReadyDays(ready).SetTotalDays(total).Save(ctx)
	if err != nil {
		return err
	}
	if count == 0 {
		return errStatisticsSourceChanged
	}
	scope.ReadyDays, scope.TotalDays = ready, total
	return nil
}

func (s *ConsumptionService) keepConsumptionRollup(ctx context.Context, scope *ent.ConsumptionRollup, input ConsumptionFilter, now time.Time) (bool, error) {
	// Let normal publication subtract removed dates first. A ranking with
	// retained history remains usable even if no viewer has opened it recently.
	if scope.TotalDays > 0 || scope.LastRequestedAt.After(now.Add(-consumptionRollupRetention)) {
		return true, nil
	}
	if scope.ProjectID == 0 && input.Dimension == ConsumptionDimensionChannel && input.Metric == ConsumptionMetricCost && !input.OmitPerformance {
		return true, nil
	}
	if input.Dimension == ConsumptionDimensionAPIKeyGroup && input.Metric == ConsumptionMetricCost && input.OmitPerformance && scope.ProjectID > 0 {
		return s.client.Project.Query().Where(project.IDEQ(scope.ProjectID), project.StatusEQ(project.StatusActive)).Exist(ctx)
	}
	return false, nil
}

func (s *ConsumptionService) retireEmptyConsumptionRollup(ctx context.Context, scope *ent.ConsumptionRollup, token string) (bool, error) {
	retired := false
	err := s.RunInTransaction(ctx, func(ctx context.Context) error {
		client := s.entFromContext(ctx)
		// Compare decoded instants after locking the header: SQLite timestamp
		// text can retain offsets that are not safe for equality or age guards.
		count, err := client.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseTokenEQ(token), consumptionrollup.RevisionEQ(scope.Revision)).SetLeaseUntil(time.Now().UTC().Add(time.Minute)).Save(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return errStatisticsSourceChanged
		}
		current, err := client.ConsumptionRollup.Query().Where(consumptionrollup.IDEQ(scope.ID)).Select(consumptionrollup.FieldLastRequestedAt).Only(ctx)
		if err != nil {
			return err
		}
		if current.LastRequestedAt.After(time.Now().UTC().Add(-consumptionRollupRetention)) {
			return nil
		}
		reader := *s
		reader.client = client
		first, err := reader.firstConsumptionDate(ctx, scope.ProjectID, ConsumptionDimension(scope.Dimension))
		if err != nil || first != nil {
			return err
		}
		if _, err := client.ConsumptionRollupDay.Delete().Where(consumptionrollupday.RollupIDEQ(scope.ID)).Exec(ctx); err != nil {
			return err
		}
		if _, err := client.ConsumptionRollupRow.Delete().Where(consumptionrolluprow.RollupIDEQ(scope.ID)).Exec(ctx); err != nil {
			return err
		}
		count, err = client.ConsumptionRollup.Delete().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseTokenEQ(token)).Exec(ctx)
		retired = count == 1
		return err
	})
	return retired, err
}

func (s *ConsumptionService) consumptionRollupDates(ctx context.Context, client *ent.Client, scope *ent.ConsumptionRollup, location *time.Location, now time.Time) ([]time.Time, error) {
	reader := *s
	reader.client = client
	first, err := reader.firstConsumptionDate(ctx, scope.ProjectID, ConsumptionDimension(scope.Dimension))
	if err != nil || first == nil {
		return nil, err
	}
	end := nextConsumptionDay(consumptionDateStart(now.In(location), location))
	var dates []time.Time
	for at := consumptionDateStart(first.In(location), location); at.Before(end); at = nextConsumptionDay(at) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dates = append(dates, at)
	}
	return dates, nil
}

func requestConsumptionRollupDays(ctx context.Context, client *ent.Client, scope *ent.ConsumptionRollup, input ConsumptionFilter, dates []time.Time, refreshAt time.Time) ([]*ent.ConsumptionSnapshot, error) {
	var jobs []*ent.ConsumptionSnapshot
	for offset := 0; offset < len(dates); offset += consumptionSlicePageDays {
		page, err := requestConsumptionDays(ctx, client, scope.ProjectID, input, dates[offset:min(offset+consumptionSlicePageDays, len(dates))], scope.Currency, nil, refreshAt, nil)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, page...)
	}
	return jobs, nil
}

func consumptionRollupDayReady(job *ent.ConsumptionSnapshot, refreshAt, observedAt time.Time) bool {
	if !job.RangeEnd.After(observedAt) {
		return job.GeneratedAt.After(time.Unix(0, 0)) && !job.Pending && job.SourceVersion == job.SnapshotVersion
	}
	return consumptionDayReady(job, refreshAt)
}

func consumptionRollupCoverage(jobs []*ent.ConsumptionSnapshot, refreshAt, observedAt time.Time) (int, []*ent.ConsumptionSnapshot) {
	ready := 0
	var pending []*ent.ConsumptionSnapshot
	for _, job := range jobs {
		if consumptionRollupDayReady(job, refreshAt, observedAt) {
			ready++
		} else {
			pending = append(pending, job)
		}
	}
	return ready, pending
}

func consumptionRollupBackfillReason(job *ent.ConsumptionSnapshot) string {
	if !job.GeneratedAt.After(time.Unix(0, 0)) {
		return "missing-history-or-formula-upgrade"
	}
	if !sameStatisticsMetadata(job.SourceVersion, job.SnapshotVersion) {
		return "metadata-changed"
	}
	return "source-revision-changed"
}

func (s *ConsumptionService) publishConsumptionRollup(ctx context.Context, scope *ent.ConsumptionRollup, token string, input ConsumptionFilter, location *time.Location, now time.Time, refreshTimes ...time.Time) error {
	_, err := s.checkAndPublishConsumptionRollup(ctx, scope, token, input, location, now, refreshTimes...)
	return err
}

func (s *ConsumptionService) checkAndPublishConsumptionRollup(ctx context.Context, scope *ent.ConsumptionRollup, token string, input ConsumptionFilter, location *time.Location, now time.Time, refreshTimes ...time.Time) (*consumptionRollupPlan, error) {
	refreshAt := scope.ResolvedAt
	if len(refreshTimes) > 0 {
		refreshAt = refreshTimes[0]
	}
	if observedAt := time.Now().UTC(); observedAt.After(now) {
		now = observedAt
	}
	opts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	if s.client.Driver().Dialect() == dialect.SQLite {
		opts = &sql.TxOptions{}
	}
	tx, err := s.client.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var pendingPlan *consumptionRollupPlan
	err = s.RunInTransaction(ent.NewTxContext(ctx, tx), func(ctx context.Context) error {
		client := s.entFromContext(ctx)
		count, err := client.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseTokenEQ(token), consumptionrollup.RevisionEQ(scope.Revision), consumptionrollup.LeaseUntilGT(time.Now().UTC())).SetLeaseUntil(time.Now().UTC().Add(2 * time.Minute)).Save(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return errStatisticsSourceChanged
		}
		dates, err := s.consumptionRollupDates(ctx, client, scope, location, now)
		if err != nil {
			return err
		}
		jobs, err := requestConsumptionRollupDays(ctx, client, scope, input, dates, refreshAt)
		if err != nil {
			return err
		}
		ready, pending := consumptionRollupCoverage(jobs, refreshAt, now)
		if len(pending) > 0 {
			pendingPlan = &consumptionRollupPlan{revision: scope.Revision, refreshAt: refreshAt, total: len(dates), ready: ready, pending: pending}
			return updateConsumptionRollupProgress(ctx, client, scope, token, ready, len(dates))
		}
		identity, err := loadConsumptionChannelIdentity(ctx, client, input.Dimension)
		if err != nil {
			return err
		}
		applied, err := client.ConsumptionRollupDay.Query().Where(consumptionrollupday.RollupIDEQ(scope.ID)).Select(consumptionrollupday.FieldStart, consumptionrollupday.FieldRevision).All(ctx)
		if err != nil {
			return err
		}
		previous := make(map[int64]string, len(applied))
		for _, day := range applied {
			previous[day.Start.Unix()] = day.Revision
		}
		var changes []consumptionRollupChange
		var changedIDs []int
		versions := make(map[int]string, len(jobs))
		hash := sha256.New()
		encoder := json.NewEncoder(hash)
		_ = encoder.Encode(scope.Key)
		_ = encoder.Encode(identity.revision(""))
		resolvedAt := now
		for _, job := range jobs {
			version := consumptionDayRevision(job)
			_ = encoder.Encode([]any{job.RangeStart.Unix(), version})
			versions[job.ID] = version
			if previous[job.RangeStart.Unix()] != version {
				changedIDs = append(changedIDs, job.ID)
			}
			delete(previous, job.RangeStart.Unix())
			if job.RangeEnd.After(now) && job.GeneratedAt.Before(resolvedAt) && job.SourceVersion != job.SnapshotVersion {
				resolvedAt = job.GeneratedAt
			}
		}
		for at := range previous {
			changes = append(changes, consumptionRollupChange{Start: time.Unix(at, 0).UTC()})
		}
		for offset := 0; offset < len(changedIDs); offset += consumptionSlicePageDays {
			rows, err := client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.IDIn(changedIDs[offset:min(offset+consumptionSlicePageDays, len(changedIDs))]...)).Select(consumptionsnapshot.FieldID, consumptionsnapshot.FieldRangeStart, consumptionsnapshot.FieldPayload).All(ctx)
			if err != nil {
				return err
			}
			for _, row := range rows {
				var result ConsumptionResult
				if err := json.Unmarshal(row.Payload, &result); err != nil {
					return fmt.Errorf("decode consumption rollup day %s: %w", row.RangeStart.Format(time.DateOnly), err)
				}
				changes = append(changes, consumptionRollupChange{Start: row.RangeStart, Revision: versions[row.ID], Result: &result})
			}
		}
		if len(changes) > 0 {
			if err := writeConsumptionRollupDays(ctx, client, scope, changes); err != nil {
				return err
			}
		}
		revision := fmt.Sprintf("%x", hash.Sum(nil))
		if revision != scope.Revision {
			if err := refreshConsumptionRollupIdentity(ctx, client, scope); err != nil {
				return err
			}
		}
		publish := client.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LeaseTokenEQ(token), consumptionrollup.RevisionEQ(scope.Revision)).
			SetRevision(revision).SetResolvedAt(resolvedAt).SetNextCheck(time.Now().UTC().Add(consumptionRollupInterval)).SetLeaseToken("").SetLeaseUntil(time.Unix(1, 0).UTC())
		if scope.ReadyDays != len(dates) || scope.TotalDays != len(dates) {
			publish.SetReadyDays(len(dates)).SetTotalDays(len(dates))
		}
		count, err = publish.Save(ctx)
		if err != nil {
			return err
		}
		if count == 0 {
			return errStatisticsSourceChanged
		}
		log.Debug(ctx, "publish consumption rollup", zap.Int("scope_id", scope.ID), zap.Int("days", len(dates)), zap.Int("changed_days", len(changes)), zap.Int("removed_days", len(previous)), zap.Time("resolved_at", resolvedAt))
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if pendingPlan == nil {
		scope.LeaseToken = ""
	}
	return pendingPlan, nil
}
