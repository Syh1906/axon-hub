package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"

	stdsql "database/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/log"
)

// The published header and its in-place cumulative rows must share one snapshot.
// Registration happens outside this read boundary so ready pages never acquire a write lock.
func (s *ConsumptionService) readAllConsumptionRanking(ctx context.Context, input ConsumptionFilter, projectUsage bool, revision, order *string, descending bool, providers []string, asOf *time.Time, offset, size int, exporting bool) (*ConsumptionRankedPage, error) {
	var project int
	var err error
	if projectUsage {
		project, err = usageStatisticsProjectID(ctx, input)
	} else {
		project, err = leaderboardProjectID(ctx, input)
	}
	if err != nil {
		return nil, err
	}
	if revision != nil && !strings.HasPrefix(*revision, consumptionRollupRevisionPrefix) {
		return nil, ErrRankingChanged
	}
	if _, err := consumptionEnum(string(input.Dimension), "USER", "API_KEY", "API_KEY_GROUP", "CHANNEL", "MODEL"); err != nil {
		return nil, err
	}
	if _, err := consumptionEnum(string(input.Metric), "COST", "CACHE"); err != nil {
		return nil, err
	}
	if order != nil {
		if _, ok := (ConsumptionMetrics{}).RankingMetric(*order); !ok {
			return nil, fmt.Errorf("unknown consumption sort field")
		}
	}
	now := time.Now().UTC()
	if asOf != nil && asOf.After(now.Add(time.Second)) {
		return nil, fmt.Errorf("invalid consumption snapshot time")
	}
	return authz.RunAsHost(ctx, s.client, "consumption-rollup-read", func(ctx context.Context) (*ConsumptionRankedPage, error) {
		var trace *consumptionRollupReadTrace
		if log.DebugEnabled(ctx) {
			trace = &consumptionRollupReadTrace{started: time.Now(), project: project, dimension: input.Dimension, exporting: exporting, offset: offset}
			defer trace.finish(ctx)
		}
		ctx = contexts.WithPrimaryRead(ctx)
		settings, err := s.system.GeneralSettings(ctx)
		if err != nil {
			return nil, err
		}
		location := s.system.TimeLocation(ctx)
		scope, err := ensureConsumptionRollup(ctx, s.client, project, input, location.String(), settings.CurrencyCode, now)
		trace.stage("scope_registration")
		if err != nil {
			return nil, err
		}
		options := &stdsql.TxOptions{ReadOnly: true, Isolation: stdsql.LevelRepeatableRead}
		if s.client.Driver().Dialect() == dialect.SQLite {
			options = &stdsql.TxOptions{}
		}
		tx, err := s.client.BeginTx(ctx, options)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		client := tx.Client()
		ctx = ent.NewContext(ctx, client)
		scope, err = client.ConsumptionRollup.Get(ctx, scope.ID)
		if ent.IsNotFound(err) {
			return nil, ErrRankingChanged
		}
		if err != nil {
			return nil, err
		}
		page := &ConsumptionRankedPage{
			Pending: scope.Revision == "", ResolvedAt: scope.ResolvedAt,
			ReadyDays: scope.ReadyDays, TotalDays: scope.TotalDays,
			Refreshing: scope.Revision == "" || scope.ReadyDays < scope.TotalDays || scope.LeaseUntil.After(now),
		}
		if page.Pending {
			page.ResolvedAt = now
			if revision == nil && asOf != nil && asOf.After(time.Unix(1, 0)) {
				page.ResolvedAt = asOf.UTC()
			}
			if revision != nil && *revision != "" {
				return nil, ErrRankingChanged
			}
			return page, nil
		}
		version := consumptionRollupRevisionPrefix + scope.Revision
		if revision != nil && *revision != version {
			return nil, ErrRankingChanged
		}
		if revision != nil && asOf != nil {
			if asOf.IsZero() || asOf.After(scope.ResolvedAt) {
				return nil, ErrRankingChanged
			}
			page.ResolvedAt = asOf.UTC()
		}
		result := &ConsumptionResult{
			Revision: version, ResolvedAt: page.ResolvedAt, GeneratedAt: scope.ResolvedAt,
			RangeEnd: page.ResolvedAt, Timezone: scope.Timezone, CurrencyCode: scope.Currency,
		}
		query := client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID), consumptionrolluprow.RankPositionGTE(0))
		trace.stage("snapshot_header")
		if input.GroupRef != nil {
			switch input.Dimension {
			case ConsumptionDimensionAPIKey:
				query.Where(consumptionrolluprow.GroupRefEQ(*input.GroupRef))
			case ConsumptionDimensionAPIKeyGroup, ConsumptionDimensionChannel:
				query.Where(consumptionrolluprow.EntityIDEQ(*input.GroupRef))
			}
		}
		fast := order == nil && input.Search == nil
		if fast {
			page.TotalCount, err = query.Clone().Count(ctx)
			trace.stage("matching_count")
			if err != nil {
				return nil, err
			}
			if err := consumptionRollupWindow(page.TotalCount, offset, size, exporting); err != nil {
				return nil, err
			}
			rows, err := query.Offset(offset).Limit(size).Order(ent.Asc(consumptionrolluprow.FieldRankPosition)).Select(consumptionrolluprow.FieldPayload).All(ctx)
			trace.stage("page_payload_read")
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				if err := appendConsumptionRollupRow(result, input.Dimension, row.Payload); err != nil {
					return nil, err
				}
			}
			trace.stage("page_payload_decode")
		} else {
			result, page.TotalCount, err = selectConsumptionRollupRows(ctx, query, result, input, providers, order, descending, offset, size, exporting, trace)
			if err != nil {
				return nil, err
			}
		}
		end := offset + min(size, page.TotalCount-offset)
		if end < page.TotalCount {
			page.NextOffset = &end
		}
		page.Result = result
		return page, nil
	})
}

func consumptionRollupWindow(total, offset, size int, exporting bool) error {
	if offset > total {
		return fmt.Errorf("invalid consumption rank offset")
	}
	if exporting && min(total-offset, size) > MaxLeaderboardExportRows {
		return ErrExportTooLarge
	}
	return nil
}

func appendConsumptionRollupRow(result *ConsumptionResult, dimension ConsumptionDimension, payload []byte) error {
	if dimension == ConsumptionDimensionModel {
		var model ConsumptionModel
		if err := json.Unmarshal(payload, &model); err != nil {
			return fmt.Errorf("decode consumption rollup model: %w", err)
		}
		result.ModelEntries = append(result.ModelEntries, &model)
	} else {
		var entry ConsumptionEntry
		if err := json.Unmarshal(payload, &entry); err != nil {
			return fmt.Errorf("decode consumption rollup entry: %w", err)
		}
		result.Entries = append(result.Entries, &entry)
	}
	return nil
}

// Rare selectors inspect cumulative summaries only. Model details are loaded for
// the selected page after filtering and sorting, never for the discarded entities.
func selectConsumptionRollupRows(ctx context.Context, query *ent.ConsumptionRollupRowQuery, result *ConsumptionResult, input ConsumptionFilter, providers []string, order *string, descending bool, offset, size int, exporting bool, trace *consumptionRollupReadTrace) (*ConsumptionResult, int, error) {
	rows, err := query.Clone().Order(ent.Asc(consumptionrolluprow.FieldRankPosition)).
		Select(consumptionrolluprow.FieldID, consumptionrolluprow.FieldSummary, consumptionrolluprow.FieldSearchTerms, consumptionrolluprow.FieldGroupRef).All(ctx)
	trace.stage("cumulative_summary_read")
	if err != nil {
		return nil, 0, err
	}
	var entityRows map[int]int
	var modelRows map[string]int
	if input.Dimension == ConsumptionDimensionModel {
		modelRows = make(map[string]int, len(rows))
	} else {
		entityRows = make(map[int]int, len(rows))
	}
	search := ""
	if input.Search != nil {
		search = strings.ToLower(strings.TrimSpace(*input.Search))
	}
	for _, row := range rows {
		if !consumptionRollupIdentityMatches(row, input, search) {
			continue
		}
		if err := appendConsumptionRollupRow(result, input.Dimension, row.Summary); err != nil {
			return nil, 0, err
		}
		if input.Dimension == ConsumptionDimensionModel {
			modelRows[result.ModelEntries[len(result.ModelEntries)-1].Model] = row.ID
		} else {
			entityRows[result.Entries[len(result.Entries)-1].ID.ID] = row.ID
		}
	}
	trace.stage("summary_decode_filter")
	result, err = orderConsumptionRanking(result, input, providers, order, descending)
	trace.stage("summary_sort")
	if err != nil {
		return nil, 0, err
	}
	total := len(result.Entries)
	if input.Dimension == ConsumptionDimensionModel {
		total = len(result.ModelEntries)
	}
	if err := consumptionRollupWindow(total, offset, size, exporting); err != nil {
		return nil, 0, err
	}
	end := offset + min(size, total-offset)
	selected := make(map[int]int, end-offset)
	ids := make([]int, 0, end-offset)
	if input.Dimension == ConsumptionDimensionModel {
		result.ModelEntries = result.ModelEntries[offset:end]
		for i, model := range result.ModelEntries {
			id := modelRows[model.Model]
			selected[id] = i
			ids = append(ids, id)
		}
	} else {
		result.Entries = result.Entries[offset:end]
		for i, entry := range result.Entries {
			id := entityRows[entry.ID.ID]
			selected[id] = i
			ids = append(ids, id)
		}
	}
	// Keep exported selections below SQLite's parameter limit as well as the
	// other dialects'; all batches still share the published read snapshot.
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		rows, err = query.Clone().Where(consumptionrolluprow.IDIn(batch...)).Select(consumptionrolluprow.FieldID, consumptionrolluprow.FieldPayload).All(ctx)
		trace.stage("page_payload_read")
		if err != nil {
			return nil, 0, err
		}
		for _, row := range rows {
			var target any
			if input.Dimension == ConsumptionDimensionModel {
				target = result.ModelEntries[selected[row.ID]]
			} else {
				target = result.Entries[selected[row.ID]]
			}
			if err := json.Unmarshal(row.Payload, target); err != nil {
				return nil, 0, fmt.Errorf("decode consumption rollup details: %w", err)
			}
		}
		trace.stage("page_payload_decode")
	}
	return result, total, nil
}

// These terms are frozen with the published version. Reading live names or
// membership here could move an entity between pages without changing the cursor.
func consumptionRollupIdentityMatches(row *ent.ConsumptionRollupRow, input ConsumptionFilter, search string) bool {
	if input.Dimension != ConsumptionDimensionAPIKey && input.Dimension != ConsumptionDimensionUser {
		return true
	}
	if input.Dimension == ConsumptionDimensionAPIKey && input.GroupRef != nil && (row.GroupRef == nil || *row.GroupRef != *input.GroupRef) {
		return false
	}
	if search == "" {
		return true
	}
	for _, term := range row.SearchTerms {
		if strings.Contains(strings.ToLower(term), search) {
			return true
		}
	}
	return false
}

// A disabled trace is a nil receiver: no clocks, stage slices or log fields are
// allocated on normal reads. Counts and stage names never expose searched data.
type consumptionRollupReadTrace struct {
	started   time.Time
	last      time.Time
	project   int
	dimension ConsumptionDimension
	exporting bool
	offset    int
	stages    []consumptionRollupReadStage
}

type consumptionRollupReadStage struct {
	name    string
	elapsed time.Duration
}

func (trace *consumptionRollupReadTrace) stage(name string) {
	if trace == nil {
		return
	}
	now := time.Now()
	previous := trace.last
	if previous.IsZero() {
		previous = trace.started
	}
	for i := range trace.stages {
		if trace.stages[i].name == name {
			trace.stages[i].elapsed += now.Sub(previous)
			trace.last = now
			return
		}
	}
	trace.stages = append(trace.stages, consumptionRollupReadStage{name: name, elapsed: now.Sub(previous)})
	trace.last = now
}

func (trace *consumptionRollupReadTrace) finish(ctx context.Context) {
	fields := make([]log.Field, 0, len(trace.stages)+5)
	for _, stage := range trace.stages {
		fields = append(fields, log.Duration(stage.name, stage.elapsed))
	}
	fields = append(fields, log.Duration("elapsed", time.Since(trace.started)),
		log.Int("project_id", trace.project), log.String("dimension", string(trace.dimension)),
		log.Bool("exporting", trace.exporting), log.Int("offset", trace.offset))
	log.Debug(ctx, "read consumption cumulative ranking", fields...)
}

const consumptionRollupRegistrationBudget = 50 * time.Millisecond

// Old reads can prepare a later cutover without changing their response. A
// shadow failure must never disable the independent daily-ranking fallback.
func (s *ConsumptionService) registerConsumptionRollupReadScope(ctx context.Context, project int, input ConsumptionFilter) {
	// Shadow work gets at most half the remaining request budget. If even
	// that reserve is unavailable, the independent daily read takes priority.
	if ctx.Err() != nil {
		return
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 2*consumptionRollupRegistrationBudget {
		return
	}
	registrationCtx, cancel := context.WithTimeout(ctx, consumptionRollupRegistrationBudget)
	defer cancel()
	_, err := authz.RunAsHost(registrationCtx, s.client, "consumption-rollup-shadow-registration", func(ctx context.Context) (struct{}, error) {
		ctx = contexts.WithPrimaryRead(ctx)
		settings, err := s.system.GeneralSettings(ctx)
		if err != nil {
			return struct{}{}, err
		}
		_, err = ensureConsumptionRollup(ctx, s.client, project, input, s.system.TimeLocation(ctx).String(), settings.CurrencyCode, time.Now().UTC())
		return struct{}{}, err
	})
	if err != nil {
		log.Warn(ctx, "register consumption ranking warmup", log.Int("project_id", project), log.String("dimension", string(input.Dimension)), log.Cause(err))
	}
}
