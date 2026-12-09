package biz

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollupday"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
)

type consumptionRollupLabel struct {
	Name            string   `json:"Name"`
	ChannelRemark   string   `json:"ChannelRemark"`
	ChannelProvider string   `json:"ChannelProvider"`
	ChannelTags     []string `json:"ChannelTags"`
	DuplicateName   bool     `json:"DuplicateName"`
}

type consumptionRollupModelFacts struct {
	Main        int64                 `json:"Main"`
	Performance int64                 `json:"Performance"`
	Cache       int64                 `json:"Cache"`
	Total       consumptionRollupMath `json:"Total"`
	Attempts    consumptionRollupMath `json:"Attempts"`
	Samples     consumptionCacheGroup `json:"Samples"`
}

type consumptionRollupAccumulator struct {
	Version int                                     `json:"Version"`
	ID      objects.GUID                            `json:"ID"`
	Model   string                                  `json:"Model"`
	Main    int64                                   `json:"Main"`
	Label   consumptionRollupLabel                  `json:"Label"`
	Total   consumptionRollupMath                   `json:"Total"`
	Models  map[string]*consumptionRollupModelFacts `json:"Models"`
}

type consumptionRollupRowState struct {
	key         string
	prior       *ent.ConsumptionRollupRow
	accumulator consumptionRollupAccumulator
	payload     []byte
	summary     []byte
	encoded     []byte
	name        string
	metrics     ConsumptionMetrics
	rank        int
	remove      bool
}

type consumptionRollupDayWrite struct {
	change   consumptionRollupChange
	prior    *ent.ConsumptionRollupDay
	previous *ConsumptionResult
	payload  []byte
}

const (
	consumptionRollupCompressThreshold = 4 << 10
	consumptionRollupInsertRows        = 50
	consumptionRollupInsertBytes       = 512 << 10
)

// Compression is confined to correction history: indexed page projections stay
// directly readable. One codec amortizes gzip's buffers across the entire batch.
type consumptionRollupDayCodec struct {
	buffer bytes.Buffer
	writer *gzip.Writer
	reader *gzip.Reader
}

func (c *consumptionRollupDayCodec) encode(result *ConsumptionResult) ([]byte, error) {
	payload, err := json.Marshal(result)
	if err != nil || len(payload) < consumptionRollupCompressThreshold {
		return payload, err
	}
	c.buffer.Reset()
	if c.writer == nil {
		c.writer, err = gzip.NewWriterLevel(&c.buffer, gzip.BestSpeed)
		if err != nil {
			return nil, err
		}
	} else {
		c.writer.Reset(&c.buffer)
	}
	if _, err := c.writer.Write(payload); err != nil {
		return nil, err
	}
	if err := c.writer.Close(); err != nil {
		return nil, err
	}
	if c.buffer.Len() >= len(payload) {
		return payload, nil
	}
	return bytes.Clone(c.buffer.Bytes()), nil
}

func (c *consumptionRollupDayCodec) decode(payload []byte, result *ConsumptionResult) error {
	if len(payload) < 2 || payload[0] != 0x1f || payload[1] != 0x8b {
		return json.Unmarshal(payload, result)
	}
	var err error
	if c.reader == nil {
		c.reader, err = gzip.NewReader(bytes.NewReader(payload))
	} else {
		err = c.reader.Reset(bytes.NewReader(payload))
	}
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(c.reader)
	if err := decoder.Decode(result); err != nil {
		return err
	}
	// Reading through EOF verifies gzip's checksum and rejects trailing JSON;
	// successfully decoding the first object alone does neither.
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("unexpected trailing consumption rollup day")
	}
	return c.reader.Close()
}

func consumptionRollupEntityKey(id objects.GUID) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("entity:%s:%d", id.Type, id.ID))))
}

func consumptionRollupModelKey(model string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("model:"+model)))
}

// The caller owns the consistent transaction, scope lease and revision CAS.
// Only changed dates are decoded; untouched history is never needed to apply a
// correction, including a correction that removes the last visible membership.
func writeConsumptionRollupDays(ctx context.Context, client *ent.Client, rollup *ent.ConsumptionRollup, changes []consumptionRollupChange) (runErr error) {
	if len(changes) == 0 {
		return nil
	}
	debug := log.DebugEnabled(ctx)
	var phaseAt time.Time
	var elapsed [3]time.Duration
	phase, appliedDays, affectedEntities := 0, 0, 0
	if debug {
		phaseAt = time.Now()
		started := phaseAt
		defer func() {
			elapsed[phase] += time.Since(phaseAt)
			log.Debug(ctx, "apply consumption rollup days",
				log.Int("rollup_id", rollup.ID), log.Int("project_id", rollup.ProjectID),
				log.String("dimension", rollup.Dimension), log.String("metric", rollup.Metric),
				log.Int("requested_days", len(changes)), log.Int("applied_days", appliedDays), log.Int("affected_entities", affectedEntities),
				log.Duration("read_prior_duration", elapsed[0]), log.Duration("prepare_sort_duration", elapsed[1]),
				log.Duration("write_duration", elapsed[2]), log.Duration("total_duration", time.Since(started)), log.Cause(runErr))
		}()
	}
	byStart := make(map[time.Time]consumptionRollupChange, len(changes))
	for _, change := range changes {
		change.Start = change.Start.UTC()
		byStart[change.Start] = change
	}
	starts := make([]time.Time, 0, len(byStart))
	for start := range byStart {
		starts = append(starts, start)
	}
	slices.SortFunc(starts, time.Time.Compare)
	priorDays := make(map[time.Time]*ent.ConsumptionRollupDay, len(starts))
	for offset := 0; offset < len(starts); offset += 100 {
		days, err := client.ConsumptionRollupDay.Query().Where(consumptionrollupday.RollupIDEQ(rollup.ID), consumptionrollupday.StartIn(starts[offset:min(offset+100, len(starts))]...)).All(ctx)
		if err != nil {
			return fmt.Errorf("read prior consumption rollup days: %w", err)
		}
		for _, day := range days {
			priorDays[day.Start.UTC()] = day
		}
	}
	dimension := ConsumptionDimension(rollup.Dimension)
	states := map[string]*consumptionRollupRowState{}
	writes := make([]consumptionRollupDayWrite, 0, len(starts))
	var codec consumptionRollupDayCodec
	for _, start := range starts {
		change := byStart[start]
		prior := priorDays[start]
		if (prior == nil && change.Result == nil) || (prior != nil && change.Result != nil && prior.Revision == change.Revision) {
			continue
		}
		write := consumptionRollupDayWrite{change: change, prior: prior}
		if prior != nil {
			write.previous = new(ConsumptionResult)
			if err := codec.decode(prior.Payload, write.previous); err != nil {
				return fmt.Errorf("decode prior consumption rollup day: %w", err)
			}
			seedConsumptionRollupRows(states, dimension, write.previous)
		}
		if change.Result != nil {
			payload, err := codec.encode(change.Result)
			if err != nil {
				return fmt.Errorf("encode consumption rollup day: %w", err)
			}
			write.payload = payload
			seedConsumptionRollupRows(states, dimension, change.Result)
		}
		writes = append(writes, write)
	}
	appliedDays, affectedEntities = len(writes), len(states)
	if len(writes) == 0 {
		return nil
	}
	keys := make([]string, 0, len(states))
	for key := range states {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for offset := 0; offset < len(keys); offset += 100 {
		rows, err := client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(rollup.ID), consumptionrolluprow.EntityKeyIn(keys[offset:min(offset+100, len(keys))]...)).All(ctx)
		if err != nil {
			return fmt.Errorf("read consumption rollup accumulators: %w", err)
		}
		for _, row := range rows {
			state := states[row.EntityKey]
			state.prior = row
			if err := json.Unmarshal(row.Accumulator, &state.accumulator); err != nil {
				return fmt.Errorf("decode consumption rollup accumulator: %w", err)
			}
			if state.accumulator.Version != 1 {
				return fmt.Errorf("unsupported consumption rollup accumulator version %d", state.accumulator.Version)
			}
		}
	}
	if debug {
		now := time.Now()
		elapsed[0], phaseAt, phase = now.Sub(phaseAt), now, 1
	}
	for _, write := range writes {
		if write.previous != nil {
			if err := applyConsumptionRollupResult(states, dimension, write.previous, -1); err != nil {
				return fmt.Errorf("subtract consumption rollup day: %w", err)
			}
		}
		if write.change.Result != nil {
			if err := applyConsumptionRollupResult(states, dimension, write.change.Result, 1); err != nil {
				return fmt.Errorf("add consumption rollup day: %w", err)
			}
		}
	}
	input := ConsumptionFilter{Dimension: dimension, Metric: ConsumptionMetric(rollup.Metric), OmitPerformance: rollup.OmitPerformance}
	for _, state := range states {
		if err := state.prepare(input); err != nil {
			return fmt.Errorf("prepare consumption rollup row: %w", err)
		}
	}
	var rankChanges []consumptionRollupRankChange
	if len(states) > 0 {
		var err error
		rankChanges, err = rankConsumptionRollupRows(ctx, client, rollup.ID, input, states)
		if err != nil {
			return err
		}
	}
	if debug {
		now := time.Now()
		elapsed[1], phaseAt, phase = now.Sub(phaseAt), now, 2
	}
	for _, change := range rankChanges {
		if err := client.ConsumptionRollupRow.UpdateOneID(change.id).SetRankPosition(change.position).Exec(ctx); err != nil {
			return fmt.Errorf("update consumption rollup rank: %w", err)
		}
	}
	if err := saveConsumptionRollupRows(ctx, client, rollup.ID, keys, states); err != nil {
		return fmt.Errorf("save consumption rollup rows: %w", err)
	}
	if err := saveConsumptionRollupDays(ctx, client, rollup.ID, writes); err != nil {
		return fmt.Errorf("save consumption rollup days: %w", err)
	}
	return nil
}

func saveConsumptionRollupDays(ctx context.Context, client *ent.Client, rollupID int, writes []consumptionRollupDayWrite) error {
	creates := make([]*ent.ConsumptionRollupDayCreate, 0, min(len(writes), consumptionRollupInsertRows))
	deletes := make([]int, 0)
	batchBytes := 0
	flush := func() error {
		if len(creates) == 0 {
			return nil
		}
		if err := client.ConsumptionRollupDay.CreateBulk(creates...).Exec(ctx); err != nil {
			return err
		}
		clear(creates)
		creates, batchBytes = creates[:0], 0
		return nil
	}
	for _, write := range writes {
		switch {
		case write.change.Result == nil:
			deletes = append(deletes, write.prior.ID)
		case write.prior == nil:
			if len(creates) > 0 && (len(creates) >= consumptionRollupInsertRows || batchBytes+len(write.payload) > consumptionRollupInsertBytes) {
				if err := flush(); err != nil {
					return err
				}
			}
			creates = append(creates, client.ConsumptionRollupDay.Create().SetRollupID(rollupID).SetStart(write.change.Start).SetRevision(write.change.Revision).SetPayload(write.payload))
			batchBytes += len(write.payload)
		default:
			update := client.ConsumptionRollupDay.UpdateOneID(write.prior.ID).SetRevision(write.change.Revision)
			if !bytes.Equal(write.prior.Payload, write.payload) {
				update.SetPayload(write.payload)
			}
			if err := update.Exec(ctx); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	for offset := 0; offset < len(deletes); offset += consumptionRollupInsertRows {
		if _, err := client.ConsumptionRollupDay.Delete().Where(consumptionrollupday.RollupIDEQ(rollupID), consumptionrollupday.IDIn(deletes[offset:min(offset+consumptionRollupInsertRows, len(deletes))]...)).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func saveConsumptionRollupRows(ctx context.Context, client *ent.Client, rollupID int, keys []string, states map[string]*consumptionRollupRowState) error {
	creates := make([]*ent.ConsumptionRollupRowCreate, 0, min(len(keys), consumptionRollupInsertRows))
	deletes := make([]int, 0)
	batchBytes := 0
	flush := func() error {
		if len(creates) == 0 {
			return nil
		}
		if err := client.ConsumptionRollupRow.CreateBulk(creates...).Exec(ctx); err != nil {
			return err
		}
		clear(creates)
		creates, batchBytes = creates[:0], 0
		return nil
	}
	for _, key := range keys {
		state := states[key]
		if state.remove {
			if state.prior != nil {
				deletes = append(deletes, state.prior.ID)
			}
			continue
		}
		if state.prior != nil {
			if err := state.save(ctx, client); err != nil {
				return err
			}
			continue
		}
		size := len(state.payload) + len(state.summary) + len(state.encoded) + len(state.name) + len(state.key)
		if len(creates) > 0 && (len(creates) >= consumptionRollupInsertRows || batchBytes+size > consumptionRollupInsertBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		create := client.ConsumptionRollupRow.Create().SetRollupID(rollupID).SetEntityKey(state.key).SetEntityID(state.accumulator.ID.ID).SetName(state.name).
			SetNillableSortCost(state.sortCost()).SetRankPosition(state.rank).SetPayload(state.payload).SetAccumulator(state.encoded)
		if state.summary != nil {
			create.SetSummary(state.summary)
		}
		creates = append(creates, create)
		batchBytes += size
	}
	if err := flush(); err != nil {
		return err
	}
	for offset := 0; offset < len(deletes); offset += consumptionRollupInsertRows {
		if _, err := client.ConsumptionRollupRow.Delete().Where(consumptionrolluprow.RollupIDEQ(rollupID), consumptionrolluprow.IDIn(deletes[offset:min(offset+consumptionRollupInsertRows, len(deletes))]...)).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func seedConsumptionRollupRows(states map[string]*consumptionRollupRowState, dimension ConsumptionDimension, day *ConsumptionResult) {
	seed := func(id objects.GUID, model string) {
		key := consumptionRollupEntityKey(id)
		if dimension == ConsumptionDimensionModel {
			key = consumptionRollupModelKey(model)
		}
		if states[key] == nil {
			states[key] = &consumptionRollupRowState{key: key, rank: -1, accumulator: consumptionRollupAccumulator{
				Version: 1, ID: id, Model: model, Models: map[string]*consumptionRollupModelFacts{},
			}}
		}
	}
	if dimension == ConsumptionDimensionModel {
		for _, model := range day.ModelEntries {
			seed(objects.GUID{}, model.Model)
		}
		return
	}
	for _, entry := range day.Entries {
		seed(entry.ID, "")
	}
	if dimension == ConsumptionDimensionChannel {
		for _, sample := range day.PerformanceSamples {
			seed(sample.ChannelID, "")
		}
		for _, sample := range day.CacheSamples {
			seed(sample.ChannelID, "")
		}
	}
}

func applyConsumptionRollupResult(states map[string]*consumptionRollupRowState, dimension ConsumptionDimension, day *ConsumptionResult, sign int) error {
	if dimension == ConsumptionDimensionModel {
		for _, model := range day.ModelEntries {
			acc := &states[consumptionRollupModelKey(model.Model)].accumulator
			if err := addConsumptionRollupCount(&acc.Main, 1, sign); err != nil {
				return err
			}
			if err := acc.Total.add(model.Metrics, sign); err != nil {
				return err
			}
		}
		return nil
	}
	for _, entry := range day.Entries {
		acc := &states[consumptionRollupEntityKey(entry.ID)].accumulator
		if err := addConsumptionRollupCount(&acc.Main, 1, sign); err != nil {
			return err
		}
		if sign > 0 {
			acc.Label = consumptionRollupLabel{Name: entry.Name, ChannelRemark: entry.ChannelRemark, ChannelProvider: entry.ChannelProvider, ChannelTags: entry.ChannelTags, DuplicateName: entry.DuplicateName}
		}
		if err := acc.Total.add(entry.Metrics, sign); err != nil {
			return err
		}
		for _, model := range entry.Models {
			facts := rangeGroup(acc.Models, model.Model)
			if err := addConsumptionRollupCount(&facts.Main, 1, sign); err != nil {
				return err
			}
			if err := facts.Total.add(model.Metrics, sign); err != nil {
				return err
			}
		}
	}
	if dimension != ConsumptionDimensionChannel {
		return nil
	}
	for _, sample := range day.PerformanceSamples {
		facts := rangeGroup(states[consumptionRollupEntityKey(sample.ChannelID)].accumulator.Models, sample.Model)
		if err := addConsumptionRollupCount(&facts.Performance, 1, sign); err != nil {
			return err
		}
		if err := facts.Attempts.add(sample.Metrics, sign); err != nil {
			return err
		}
	}
	for _, sample := range day.CacheSamples {
		facts := rangeGroup(states[consumptionRollupEntityKey(sample.ChannelID)].accumulator.Models, sample.Model)
		if err := addConsumptionRollupCount(&facts.Cache, 1, sign); err != nil {
			return err
		}
		for _, count := range [...]struct {
			total *int64
			value int64
		}{{&facts.Samples.Samples, sample.Samples}, {&facts.Samples.Eligible, sample.Eligible}, {&facts.Samples.Theoretical, sample.Theoretical}, {&facts.Samples.Observed, sample.Observed}} {
			if err := addConsumptionRollupCount(count.total, count.value, sign); err != nil {
				return err
			}
		}
	}
	return nil
}

func (state *consumptionRollupRowState) prepare(input ConsumptionFilter) error {
	acc := &state.accumulator
	for name, model := range acc.Models {
		if model.Main == 0 && model.Performance == 0 && model.Cache == 0 {
			delete(acc.Models, name)
		}
	}
	state.remove = acc.Main == 0 && len(acc.Models) == 0
	if state.remove {
		return nil
	}
	state.rank = -1
	state.payload = []byte("null")
	if acc.Main > 0 {
		metrics, err := acc.Total.metrics()
		if err != nil {
			return err
		}
		if input.Dimension == ConsumptionDimensionModel {
			state.name, state.metrics = acc.Model, metrics
			state.payload, err = json.Marshal(ConsumptionModel{Model: acc.Model, Metrics: metrics})
			if err != nil {
				return err
			}
			state.summary = state.payload
		} else if err := state.prepareEntry(input, metrics); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(acc)
	if err != nil {
		return err
	}
	state.encoded = encoded
	return nil
}

func (state *consumptionRollupRowState) prepareEntry(input ConsumptionFilter, metrics ConsumptionMetrics) error {
	acc := &state.accumulator
	label := acc.Label
	entry := ConsumptionEntry{ID: acc.ID, Name: label.Name, ChannelRemark: label.ChannelRemark, ChannelProvider: label.ChannelProvider, ChannelTags: label.ChannelTags, DuplicateName: label.DuplicateName, Metrics: metrics, Models: []*ConsumptionModel{}}
	for name, facts := range acc.Models {
		if facts.Main == 0 {
			continue
		}
		m, err := facts.Total.metrics()
		if err != nil {
			return err
		}
		if input.Dimension == ConsumptionDimensionChannel {
			attempts, err := facts.Attempts.metrics()
			if err != nil {
				return err
			}
			applyConsumptionRollupPerformance(&m, attempts)
			m.CacheCoefficient = facts.Samples.coefficient()
			facts.Samples.attach(&m)
		}
		entry.Models = append(entry.Models, &ConsumptionModel{Model: name, Metrics: m})
	}
	sortConsumptionModels(entry.Models, input)
	if input.Dimension == ConsumptionDimensionChannel {
		var attempts consumptionRollupMath
		// Stable model order preserves equal-channel ordering for floating-point
		// performance averages, independently of map iteration and day batches.
		for _, model := range entry.Models {
			facts := acc.Models[model.Model]
			m, err := facts.Attempts.metrics()
			if err != nil {
				return err
			}
			if err := attempts.add(m, 1); err != nil {
				return err
			}
		}
		performance, err := attempts.metrics()
		if err != nil {
			return err
		}
		applyConsumptionRollupPerformance(&entry.Metrics, performance)
		var cache consumptionCacheGroup
		for _, facts := range acc.Models {
			for _, count := range [...]struct {
				total *int64
				value int64
			}{{&cache.Samples, facts.Samples.Samples}, {&cache.Eligible, facts.Samples.Eligible}, {&cache.Theoretical, facts.Samples.Theoretical}, {&cache.Observed, facts.Samples.Observed}} {
				if err := addConsumptionRollupCount(count.total, count.value, 1); err != nil {
					return err
				}
			}
		}
		entry.Metrics.CacheCoefficient = cache.coefficient()
		cache.attach(&entry.Metrics)
	}
	state.name, state.metrics = entry.Name, entry.Metrics
	payload, err := json.Marshal(entry)
	state.payload = payload
	if err != nil {
		return err
	}
	entry.Models = nil
	state.summary, err = json.Marshal(entry)
	return err
}

func applyConsumptionRollupPerformance(target *ConsumptionMetrics, source ConsumptionMetrics) {
	target.SuccessCount, target.OutcomeCount, target.SuccessRate = source.SuccessCount, source.OutcomeCount, source.SuccessRate
	target.FirstTokenSum, target.FirstTokenCount, target.AvgFirstTokenMs = source.FirstTokenSum, source.FirstTokenCount, source.AvgFirstTokenMs
	target.SpeedSum, target.SpeedSampleCount, target.AvgTokensPerSecond = source.SpeedSum, source.SpeedSampleCount, source.AvgTokensPerSecond
}

type consumptionRollupRank struct {
	key     string
	id      int
	name    string
	metrics ConsumptionMetrics
	prior   *ent.ConsumptionRollupRow
}

type consumptionRollupRankChange struct {
	id       int
	position int
}

func rankConsumptionRollupRows(ctx context.Context, client *ent.Client, rollupID int, input ConsumptionFilter, states map[string]*consumptionRollupRowState) ([]consumptionRollupRankChange, error) {
	fields := []string{consumptionrolluprow.FieldID, consumptionrolluprow.FieldEntityKey, consumptionrolluprow.FieldEntityID, consumptionrolluprow.FieldName, consumptionrolluprow.FieldSortCost, consumptionrolluprow.FieldRankPosition}
	if input.Metric == ConsumptionMetricCache {
		fields = append(fields, consumptionrolluprow.FieldSummary)
	}
	rows, err := client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(rollupID), consumptionrolluprow.RankPositionGTE(0)).Select(fields...).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("read consumption rollup ranks: %w", err)
	}
	ranks := make([]consumptionRollupRank, 0, len(rows)+len(states))
	for _, row := range rows {
		if states[row.EntityKey] != nil {
			continue
		}
		rank := consumptionRollupRank{key: row.EntityKey, id: row.EntityID, name: row.Name, prior: row}
		if input.Metric == ConsumptionMetricCache {
			var parent struct {
				Metrics ConsumptionMetrics `json:"metrics"`
			}
			if err := json.Unmarshal(row.Summary, &parent); err != nil {
				return nil, fmt.Errorf("decode consumption rollup rank: %w", err)
			}
			rank.metrics = parent.Metrics
		} else if input.Dimension == ConsumptionDimensionChannel {
			rank.metrics.BilledCost = row.SortCost
		} else if row.SortCost != nil {
			rank.metrics.TotalCost = *row.SortCost
		}
		ranks = append(ranks, rank)
	}
	for key, state := range states {
		if !state.remove && state.accumulator.Main > 0 {
			ranks = append(ranks, consumptionRollupRank{key: key, id: state.accumulator.ID.ID, name: state.name, metrics: state.metrics, prior: state.prior})
		}
	}
	slices.SortFunc(ranks, func(a, b consumptionRollupRank) int {
		if input.Metric == ConsumptionMetricCache {
			if input.Dimension == ConsumptionDimensionChannel {
				if order := compareOptionalDescending(a.metrics.CacheCoefficient, b.metrics.CacheCoefficient); order != 0 {
					return order
				}
			}
			if order := compareOptionalDescending(a.metrics.CacheHitRate, b.metrics.CacheHitRate); order != 0 {
				return order
			}
			if order := cmp.Compare(b.metrics.RequestCount, a.metrics.RequestCount); order != 0 {
				return order
			}
		} else if order := compareConsumptionCost(a.metrics, b.metrics, input.Dimension); order != 0 {
			return order
		}
		if input.Dimension == ConsumptionDimensionModel {
			return strings.Compare(a.name, b.name)
		}
		return cmp.Compare(a.id, b.id)
	})
	var changes []consumptionRollupRankChange
	for position, rank := range ranks {
		if state := states[rank.key]; state != nil {
			state.rank = position
		} else if rank.prior.RankPosition != position {
			changes = append(changes, consumptionRollupRankChange{id: rank.prior.ID, position: position})
		}
	}
	return changes, nil
}

func (state *consumptionRollupRowState) sortCost() *float64 {
	if state.rank < 0 {
		return nil
	}
	if state.accumulator.ID.Type == ent.TypeChannel {
		return state.metrics.BilledCost
	}
	return &state.metrics.TotalCost
}

func (state *consumptionRollupRowState) save(ctx context.Context, client *ent.Client) error {
	prior := state.prior
	nameChanged, rankChanged := prior.Name != state.name, prior.RankPosition != state.rank
	payloadChanged, summaryChanged := !bytes.Equal(prior.Payload, state.payload), !bytes.Equal(prior.Summary, state.summary)
	accumulatorChanged := !bytes.Equal(prior.Accumulator, state.encoded)
	cost := state.sortCost()
	costChanged := (cost == nil) != (prior.SortCost == nil) || (cost != nil && prior.SortCost != nil && *cost != *prior.SortCost)
	if !nameChanged && !rankChanged && !payloadChanged && !summaryChanged && !accumulatorChanged && !costChanged {
		return nil
	}
	update := client.ConsumptionRollupRow.UpdateOneID(prior.ID)
	if nameChanged {
		update.SetName(state.name)
	}
	if rankChanged {
		update.SetRankPosition(state.rank)
	}
	if payloadChanged {
		update.SetPayload(state.payload)
	}
	if accumulatorChanged {
		update.SetAccumulator(state.encoded)
	}
	if summaryChanged {
		if state.summary == nil {
			update.ClearSummary()
		} else {
			update.SetSummary(state.summary)
		}
	}
	if costChanged {
		if cost == nil {
			update.ClearSortCost()
		} else {
			update.SetSortCost(*cost)
		}
	}
	return update.Exec(ctx)
}
