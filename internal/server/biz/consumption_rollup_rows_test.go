package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollupday"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
)

func newConsumptionRollupWriterFixture(t *testing.T, dimension ConsumptionDimension, metric ConsumptionMetric) (context.Context, *ent.Client, *ent.ConsumptionRollup) {
	t.Helper()
	client := enttest.NewEntClient(t, "sqlite3", fmt.Sprintf("file:rollup_rows_%p?mode=memory&_fk=0", t))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return authz.WithTestBypass(context.Background()), client, &ent.ConsumptionRollup{ID: 1, Dimension: string(dimension), Metric: string(metric)}
}

func applyConsumptionRollupWriterChanges(ctx context.Context, client *ent.Client, rollup *ent.ConsumptionRollup, changes ...consumptionRollupChange) error {
	tx, err := client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writeConsumptionRollupDays(ctx, tx.Client(), rollup, changes); err != nil {
		return err
	}
	return tx.Commit()
}

func consumptionRollupWriterEntries(t *testing.T, ctx context.Context, client *ent.Client, rollupID int) ([]*ent.ConsumptionRollupRow, []*ConsumptionEntry) {
	t.Helper()
	rows := client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(rollupID), consumptionrolluprow.RankPositionGTE(0)).Order(ent.Asc(consumptionrolluprow.FieldRankPosition)).AllX(ctx)
	entries := make([]*ConsumptionEntry, 0, len(rows))
	for position, row := range rows {
		require.Equal(t, position, row.RankPosition)
		var entry, summary ConsumptionEntry
		require.NoError(t, json.Unmarshal(row.Payload, &entry))
		require.NoError(t, json.Unmarshal(row.Summary, &summary))
		require.Nil(t, summary.Models)
		require.Equal(t, entry.Metrics, summary.Metrics)
		require.Equal(t, entry.ID, summary.ID)
		entries = append(entries, &entry)
	}
	return rows, entries
}

func TestConsumptionRollupWriterReplacesAndContractsDays(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	entry := func(id int, name, model string, cost float64) *ConsumptionEntry {
		m := ConsumptionMetrics{RequestCount: 1, TotalCost: cost, PricedCost: cost, PricedRequestCount: 1}
		return &ConsumptionEntry{ID: objects.GUID{Type: ent.TypeAPIKey, ID: id}, Name: name, Metrics: m, Models: []*ConsumptionModel{{Model: model, Metrics: m}}}
	}
	first := consumptionRollupChange{Start: start, Revision: "one", Result: &ConsumptionResult{Entries: []*ConsumptionEntry{entry(1, "old name", "a", 10), entry(2, "zero", "a", 0)}}}
	second := consumptionRollupChange{Start: start.AddDate(0, 0, 1), Revision: "two", Result: &ConsumptionResult{Entries: []*ConsumptionEntry{entry(1, "old name", "b", 3), entry(3, "removed", "a", 20)}}}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, first, second))
	rows, entries := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Len(t, entries, 3)
	require.Equal(t, []int{3, 1, 2}, []int{entries[0].ID.ID, entries[1].ID.ID, entries[2].ID.ID})
	require.Equal(t, 13.0, entries[1].Metrics.TotalCost)
	require.Len(t, entries[1].Models, 2)
	originalID, originalKey := rows[1].ID, rows[1].EntityKey
	mutations := 0
	client.ConsumptionRollupRow.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			mutations++
			return next.Mutate(ctx, mutation)
		})
	})
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, second, first, second))
	require.Zero(t, mutations, "reapplying immutable source revisions must not rewrite entity rows")

	second.Revision = "replacement"
	second.Result = &ConsumptionResult{Entries: []*ConsumptionEntry{entry(1, "renamed", "c", 4)}}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, second))
	rows, entries = consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Len(t, entries, 2)
	require.Equal(t, originalID, rows[0].ID)
	require.Equal(t, originalKey, rows[0].EntityKey)
	require.Equal(t, "renamed", entries[0].Name)
	require.Equal(t, 14.0, entries[0].Metrics.TotalCost)
	require.Equal(t, 2, entries[0].Metrics.RequestCount)
	require.Equal(t, []string{"a", "c"}, []string{entries[0].Models[0].Model, entries[0].Models[1].Model})

	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start}))
	_, entries = consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Len(t, entries, 1)
	require.Equal(t, "renamed", entries[0].Name)
	require.Equal(t, 4.0, entries[0].Metrics.TotalCost)
	require.Len(t, entries[0].Models, 1)
	require.Equal(t, "c", entries[0].Models[0].Model)
	require.Equal(t, 1, client.ConsumptionRollupDay.Query().Where(consumptionrollupday.RollupIDEQ(rollup.ID)).CountX(ctx))
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: second.Start}, consumptionRollupChange{Start: start.AddDate(0, 0, -10)}))
	require.Zero(t, client.ConsumptionRollupRow.Query().CountX(ctx))
	require.Zero(t, client.ConsumptionRollupDay.Query().CountX(ctx))
}

func TestConsumptionRollupWriterRetainsSampleOnlyDays(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionChannel, ConsumptionMetricCost)
	id := objects.GUID{Type: ent.TypeChannel, ID: 11}
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	samples := consumptionRollupChange{Start: start, Revision: "samples", Result: &ConsumptionResult{
		PerformanceSamples: []*ConsumptionPerformanceSample{
			{ChannelID: id, Model: "m", Metrics: ConsumptionMetrics{SuccessCount: 1, OutcomeCount: 1, FirstTokenSum: 100, FirstTokenCount: 1, SpeedSum: 40, SpeedSampleCount: 1}},
			{ChannelID: id, Model: "not-in-billing", Metrics: ConsumptionMetrics{SpeedSum: 1000, SpeedSampleCount: 1}},
		},
		CacheSamples: []*ConsumptionCacheSample{
			{ChannelID: id, Model: "m", Samples: 2, Eligible: 2, Theoretical: 100, Observed: 60},
			{ChannelID: id, Model: "not-in-billing", Samples: 1, Eligible: 1, Theoretical: 100, Observed: 20},
		},
	}}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, samples))
	row := client.ConsumptionRollupRow.Query().OnlyX(ctx)
	require.Equal(t, -1, row.RankPosition)
	require.JSONEq(t, "null", string(row.Payload))
	require.Nil(t, row.Summary)
	m := ConsumptionMetrics{RequestCount: 1, TotalCost: 9, BilledCost: lo.ToPtr(0.0), ChannelCost: lo.ToPtr(0.0), PricedRequestCount: 1}
	child := m
	child.PricedRequestCount = 2
	main := consumptionRollupChange{Start: start.AddDate(0, 0, 1), Revision: "main", Result: &ConsumptionResult{
		Entries:            []*ConsumptionEntry{{ID: id, Name: "channel", Metrics: m, Models: []*ConsumptionModel{{Model: "m", Metrics: child}}}},
		PerformanceSamples: []*ConsumptionPerformanceSample{{ChannelID: id, Model: "m", Metrics: ConsumptionMetrics{OutcomeCount: 1, FirstTokenSum: 300, FirstTokenCount: 1, SpeedSum: 80, SpeedSampleCount: 1}}},
		CacheSamples:       []*ConsumptionCacheSample{{ChannelID: id, Model: "m", Samples: 3, Eligible: 3, Theoretical: 200, Observed: 140}},
	}}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, main))
	_, entries := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Len(t, entries, 1)
	e := entries[0]
	require.Equal(t, lo.ToPtr(0.0), e.Metrics.BilledCost)
	require.Equal(t, lo.ToPtr(0.0), e.Metrics.ChannelCost)
	require.Equal(t, 1, e.Metrics.PricedRequestCount, "channel parent billing denominators are not model sums")
	require.Equal(t, 2, e.Models[0].Metrics.PricedRequestCount)
	require.Equal(t, lo.ToPtr(0.5), e.Metrics.SuccessRate)
	require.Equal(t, lo.ToPtr(200.0), e.Metrics.AvgFirstTokenMs)
	require.Equal(t, lo.ToPtr(60.0), e.Metrics.AvgTokensPerSecond)
	require.Equal(t, int64(6), e.Metrics.CoefficientSamples)
	require.Equal(t, int64(400), e.Metrics.CoefficientTheoretical)
	require.Equal(t, int64(220), e.Metrics.CoefficientObserved)
	require.Equal(t, lo.ToPtr(1650), e.Metrics.CacheCoefficient)
	require.Len(t, e.Models, 1)
	require.Equal(t, int64(5), e.Models[0].Metrics.CoefficientSamples)
	require.Equal(t, lo.ToPtr(1999), e.Models[0].Metrics.CacheCoefficient)

	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: main.Start}))
	row = client.ConsumptionRollupRow.Query().OnlyX(ctx)
	require.Equal(t, -1, row.RankPosition)
	require.Nil(t, row.Summary)
	main.Start = main.Start.AddDate(0, 0, 1)
	main.Revision = "main-again"
	main.Result.PerformanceSamples, main.Result.CacheSamples = nil, nil
	main.Result.Entries[0].Metrics.BilledCost, main.Result.Entries[0].Metrics.ChannelCost = nil, nil
	main.Result.Entries[0].Models[0].Metrics.BilledCost, main.Result.Entries[0].Models[0].Metrics.ChannelCost = nil, nil
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, main))
	_, entries = consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Equal(t, lo.ToPtr(40.0), entries[0].Metrics.AvgTokensPerSecond)
	require.Nil(t, entries[0].Metrics.BilledCost)
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: samples.Start}))
	_, entries = consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Nil(t, entries[0].Metrics.SuccessRate)
	require.Nil(t, entries[0].Metrics.AvgTokensPerSecond)
	require.Nil(t, entries[0].Metrics.CacheCoefficient)
	require.Zero(t, entries[0].Metrics.CoefficientSamples)
	require.Nil(t, entries[0].Models[0].Metrics.CacheCoefficient)
}

func TestConsumptionRollupWriterDimensionMembershipAndOrdering(t *testing.T) {
	modelPrefix := strings.Repeat("model-", 11)
	for _, dimension := range []ConsumptionDimension{ConsumptionDimensionAPIKeyGroup, ConsumptionDimensionAPIKey, ConsumptionDimensionUser, ConsumptionDimensionChannel, ConsumptionDimensionModel} {
		for _, metric := range []ConsumptionMetric{ConsumptionMetricCost, ConsumptionMetricCache} {
			t.Run(string(dimension)+"/"+string(metric), func(t *testing.T) {
				ctx, client, rollup := newConsumptionRollupWriterFixture(t, dimension, metric)
				start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
				day := &ConsumptionResult{}
				for _, id := range []int{3, 2, 1} {
					m := ConsumptionMetrics{RequestCount: 1, TotalCost: 7, CacheInputTokens: 10, CacheReadTokens: 5}
					if id != 3 {
						m.BilledCost = lo.ToPtr(0.0)
					}
					if metric == ConsumptionMetricCache && id == 3 {
						m.CacheReadTokens = 9
					}
					if dimension == ConsumptionDimensionModel {
						day.ModelEntries = append(day.ModelEntries, &ConsumptionModel{Model: fmt.Sprintf("%s%d", modelPrefix, id), Metrics: m})
					} else {
						entityType := ent.TypeAPIKey
						switch dimension {
						case ConsumptionDimensionUser:
							entityType = ent.TypeUser
						case ConsumptionDimensionChannel:
							entityType = ent.TypeChannel
						case ConsumptionDimensionAPIKeyGroup:
							entityType = "APIKeyGroup"
						}
						day.Entries = append(day.Entries, &ConsumptionEntry{ID: objects.GUID{Type: entityType, ID: id}, Name: "same name", Metrics: m, Models: []*ConsumptionModel{{Model: "m", Metrics: m}}})
					}
				}
				require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start, Revision: "initial", Result: day}))
				rows := client.ConsumptionRollupRow.Query().Order(ent.Asc(consumptionrolluprow.FieldRankPosition)).AllX(ctx)
				require.Len(t, rows, 3)
				want := []int{1, 2, 3}
				if metric == ConsumptionMetricCache {
					want = []int{3, 1, 2}
				}
				for rank, id := range want {
					require.Equal(t, rank, rows[rank].RankPosition)
					if dimension == ConsumptionDimensionModel {
						var model ConsumptionModel
						require.NoError(t, json.Unmarshal(rows[rank].Payload, &model))
						require.Equal(t, fmt.Sprintf("%s%d", modelPrefix, id), model.Model)
						require.Equal(t, model.Model, rows[rank].Name)
						require.Equal(t, rows[rank].Payload, rows[rank].Summary)
					} else {
						require.Equal(t, id, rows[rank].EntityID)
					}
				}
				// Replacing a date changes membership, not merely its numeric totals.
				if dimension == ConsumptionDimensionModel {
					day.ModelEntries = day.ModelEntries[:1]
				} else {
					day.Entries = day.Entries[:1]
				}
				require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start, Revision: "contracted", Result: day}))
				require.Equal(t, 1, client.ConsumptionRollupRow.Query().CountX(ctx))
				require.Equal(t, 0, client.ConsumptionRollupRow.Query().OnlyX(ctx).RankPosition)
			})
		}
	}
}

func TestConsumptionRollupWriterRejectsOverflowAtomically(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	day := func(tokens int64, cost float64) *ConsumptionResult {
		return &ConsumptionResult{Entries: []*ConsumptionEntry{{ID: objects.GUID{Type: ent.TypeAPIKey, ID: 1}, Name: "key", Metrics: ConsumptionMetrics{RequestCount: 1, TotalTokens: tokens, TotalCost: cost}}}}
	}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start, Revision: "valid", Result: day(math.MaxInt64, 1)}))
	before := client.ConsumptionRollupRow.Query().OnlyX(ctx)
	err := applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start.AddDate(0, 0, 1), Revision: "overflow", Result: day(1, 2)})
	require.ErrorContains(t, err, "bounds")
	after := client.ConsumptionRollupRow.Query().OnlyX(ctx)
	require.Equal(t, before.Accumulator, after.Accumulator)
	require.Equal(t, before.Payload, after.Payload)
	require.Equal(t, 1, client.ConsumptionRollupDay.Query().CountX(ctx))
	err = applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start, Revision: "nan", Result: day(0, math.NaN())})
	require.Error(t, err)
	require.Equal(t, "valid", client.ConsumptionRollupDay.Query().OnlyX(ctx).Revision)
}

func TestConsumptionRollupWriterUpdatesOnlyChangedRanks(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	entry := func(id int, cost float64) *ConsumptionEntry {
		return &ConsumptionEntry{ID: objects.GUID{Type: ent.TypeAPIKey, ID: id}, Name: fmt.Sprintf("key-%d", id), Metrics: ConsumptionMetrics{RequestCount: 1, TotalCost: cost}}
	}
	first := consumptionRollupChange{Start: start, Revision: "base", Result: &ConsumptionResult{Entries: []*ConsumptionEntry{entry(1, 10), entry(2, 20)}}}
	second := consumptionRollupChange{Start: start.AddDate(0, 0, 1), Revision: "third", Result: &ConsumptionResult{Entries: []*ConsumptionEntry{entry(3, 15)}}}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, first, second))
	mutations := 0
	client.ConsumptionRollupRow.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			mutations++
			return next.Mutate(ctx, mutation)
		})
	})
	second.Revision = "new-leader"
	second.Result.Entries[0].Metrics.TotalCost = 25
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, second))
	_, entries := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Equal(t, []int{3, 2, 1}, []int{entries[0].ID.ID, entries[1].ID.ID, entries[2].ID.ID})
	require.Equal(t, 2, mutations, "unchanged last place must not be rewritten")
	mutations = 0
	second.Revision = "same-order"
	second.Result.Entries[0].Metrics.TotalCost = 26
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, second))
	require.Equal(t, 1, mutations, "numeric correction with unchanged ranks rewrites only the affected entity")
}

func TestConsumptionRollupWriterKeepsScopesIndependent(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
	other := *rollup
	other.ID = rollup.ID + 1
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	day := func(cost float64) *ConsumptionResult {
		return &ConsumptionResult{Entries: []*ConsumptionEntry{{ID: objects.GUID{Type: ent.TypeAPIKey, ID: 1}, Name: "same key", Metrics: ConsumptionMetrics{TotalCost: cost, RequestCount: 1}}}}
	}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start, Revision: "one", Result: day(1)}))
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, &other, consumptionRollupChange{Start: start, Revision: "two", Result: day(100)}))
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: start}))
	_, entries := consumptionRollupWriterEntries(t, ctx, client, other.ID)
	require.Len(t, entries, 1)
	require.Equal(t, 100.0, entries[0].Metrics.TotalCost)
	require.Equal(t, "two", client.ConsumptionRollupDay.Query().Where(consumptionrollupday.RollupIDEQ(other.ID)).OnlyX(ctx).Revision)
}

func consumptionRollupCompressionResult(entities int) *ConsumptionResult {
	result := &ConsumptionResult{Timezone: "Asia/Shanghai", CurrencyCode: "USD"}
	for id := 1; id <= entities; id++ {
		metrics := ConsumptionMetrics{RequestCount: 3, TotalCost: float64(id), BilledCost: lo.ToPtr(float64(id)), TotalTokens: 300, PricedRequestCount: 3, PricedCost: float64(id)}
		entry := &ConsumptionEntry{ID: objects.GUID{Type: ent.TypeAPIKey, ID: id}, Name: fmt.Sprintf("compression-key-%03d", id), Metrics: metrics}
		for model := range 3 {
			child := metrics
			child.RequestCount, child.TotalTokens, child.PricedRequestCount = 1, 100, 1
			child.TotalCost, child.PricedCost, child.BilledCost = metrics.TotalCost/3, metrics.TotalCost/3, lo.ToPtr(metrics.TotalCost/3)
			entry.Models = append(entry.Models, &ConsumptionModel{Model: fmt.Sprintf("model-%d", model), Metrics: child})
		}
		result.Entries = append(result.Entries, entry)
	}
	return result
}

func TestConsumptionRollupWriterMixedDayEncodings(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	small, large := consumptionRollupCompressionResult(1), consumptionRollupCompressionResult(96)
	changes := []consumptionRollupChange{
		{Start: start, Revision: "small", Result: small},
		{Start: start.AddDate(0, 0, 1), Revision: "legacy-large", Result: large},
		{Start: start.AddDate(0, 0, 2), Revision: "gzip-large", Result: large},
	}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, changes...))
	days := client.ConsumptionRollupDay.Query().Order(ent.Asc(consumptionrollupday.FieldStart)).AllX(ctx)
	require.Len(t, days, 3)
	require.True(t, json.Valid(days[0].Payload), "small contributions stay directly readable JSON")
	rawLarge, err := json.Marshal(large)
	require.NoError(t, err)
	for _, day := range days[1:] {
		require.True(t, bytes.HasPrefix(day.Payload, []byte{0x1f, 0x8b}))
		require.Less(t, len(day.Payload), len(rawLarge)/4)
	}
	// Simulate the large uncompressed contribution written before this upgrade.
	client.ConsumptionRollupDay.UpdateOneID(days[1].ID).SetPayload(rawLarge).ExecX(ctx)
	_, before := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Len(t, before, 96)
	require.Equal(t, 192.0, before[0].Metrics.TotalCost)
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: changes[1].Start, Revision: "contracted-to-small", Result: small}))
	_, contracted := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Len(t, contracted, 96, "membership from the untouched compressed date survives")
	require.Equal(t, 96.0, contracted[0].Metrics.TotalCost)
	require.Equal(t, 3, contracted[0].Metrics.RequestCount)
	require.True(t, json.Valid(client.ConsumptionRollupDay.GetX(ctx, days[1].ID).Payload))
	changes[1].Revision = "expanded-to-large"
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, changes[1]))
	_, expanded := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Equal(t, before, expanded)
	require.True(t, bytes.HasPrefix(client.ConsumptionRollupDay.GetX(ctx, days[1].ID).Payload, []byte{0x1f, 0x8b}))
	for _, change := range changes {
		require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, consumptionRollupChange{Start: change.Start}))
	}
	require.Zero(t, client.ConsumptionRollupRow.Query().CountX(ctx), "all raw and gzip contributions are fully subtracted")
	require.Zero(t, client.ConsumptionRollupDay.Query().CountX(ctx))
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, changes...))
	_, restored := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Equal(t, before, restored, "bulk refill reconstructs every parent, child, count and optional cost")
	for _, row := range client.ConsumptionRollupRow.Query().AllX(ctx) {
		require.True(t, json.Valid(row.Payload), "foreground projections must not be compressed")
		require.True(t, json.Valid(row.Summary))
	}
}

func TestConsumptionRollupWriterCorruptCompressedDayIsAtomic(t *testing.T) {
	for _, corruption := range []string{"checksum", "truncated", "header", "raw-json"} {
		t.Run(corruption, func(t *testing.T) {
			ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
			start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
			changes := []consumptionRollupChange{
				{Start: start, Revision: "first", Result: consumptionRollupCompressionResult(96)},
				{Start: start.AddDate(0, 0, 1), Revision: "second", Result: consumptionRollupCompressionResult(96)},
			}
			require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, changes...))
			days := client.ConsumptionRollupDay.Query().Order(ent.Asc(consumptionrollupday.FieldStart)).AllX(ctx)
			payload := bytes.Clone(days[1].Payload)
			switch corruption {
			case "checksum":
				payload[len(payload)-8] ^= 1
			case "truncated":
				payload = payload[:len(payload)-4]
			case "header":
				payload = []byte{0x1f, 0x8b, 0xff, 0xff}
			case "raw-json":
				payload = []byte(`{"entries":[`)
			}
			client.ConsumptionRollupDay.UpdateOneID(days[1].ID).SetPayload(payload).ExecX(ctx)
			before := client.ConsumptionRollupRow.Query().Order(ent.Asc(consumptionrolluprow.FieldID)).AllX(ctx)
			err := applyConsumptionRollupWriterChanges(ctx, client, rollup,
				consumptionRollupChange{Start: changes[0].Start, Revision: "replacement", Result: consumptionRollupCompressionResult(1)},
				consumptionRollupChange{Start: changes[1].Start})
			require.ErrorContains(t, err, "decode prior consumption rollup day")
			after := client.ConsumptionRollupRow.Query().Order(ent.Asc(consumptionrolluprow.FieldID)).AllX(ctx)
			require.Len(t, after, len(before))
			for i, row := range before {
				require.Equal(t, row.ID, after[i].ID)
				require.Equal(t, row.Payload, after[i].Payload)
				require.Equal(t, row.Summary, after[i].Summary)
				require.Equal(t, row.Accumulator, after[i].Accumulator)
				require.Equal(t, row.RankPosition, after[i].RankPosition)
			}
			require.Equal(t, "first", client.ConsumptionRollupDay.GetX(ctx, days[0].ID).Revision)
			require.Equal(t, days[0].Payload, client.ConsumptionRollupDay.GetX(ctx, days[0].ID).Payload)
			require.Equal(t, payload, client.ConsumptionRollupDay.GetX(ctx, days[1].ID).Payload)
		})
	}
}

func TestConsumptionRollupWriterBatchesFullDateRange(t *testing.T) {
	ctx, client, rollup := newConsumptionRollupWriterFixture(t, ConsumptionDimensionAPIKey, ConsumptionMetricCost)
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	changes := make([]consumptionRollupChange, 365)
	for i := range changes {
		changes[i] = consumptionRollupChange{Start: start.AddDate(0, 0, i), Revision: fmt.Sprintf("day-%d", i), Result: consumptionRollupCompressionResult(1)}
	}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, changes...))
	require.Equal(t, len(changes), client.ConsumptionRollupDay.Query().CountX(ctx))
	_, entries := consumptionRollupWriterEntries(t, ctx, client, rollup.ID)
	require.Equal(t, 365.0, entries[0].Metrics.TotalCost)
	deletes := slices.Clone(changes)
	for i := range deletes {
		deletes[i].Result = nil
	}
	require.NoError(t, applyConsumptionRollupWriterChanges(ctx, client, rollup, deletes...))
	require.Zero(t, client.ConsumptionRollupDay.Query().CountX(ctx))
	require.Zero(t, client.ConsumptionRollupRow.Query().CountX(ctx))
}
