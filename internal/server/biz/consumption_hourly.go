package biz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionsnapshot"
)

// Hour facts share the durable summary store, but never enter the date-job
// queue: query is NULL and pending is false. Their keys have a separate format
// version. The public date payload and its revision contract remain unchanged.
type consumptionHour struct {
	key        string
	start, end time.Time
	version    string
	stored     *ent.ConsumptionSnapshot
}

type consumptionHourPayload struct {
	Rows     []consumptionGroup      `json:"rows"`
	Attempts []consumptionGroup      `json:"attempts"`
	Cache    []consumptionCacheGroup `json:"cache"`
}

func (s *ConsumptionService) consumptionHours(ctx context.Context, query consumptionDayQuery, withPayload bool) ([]consumptionHour, error) {
	query.Filter = consumptionHourlyFilter(query.Filter)
	if query.Filter.exactGroupCost() {
		// 密钥、用户、分组和模型仍共用一份小时数据，旧版小时缺少十进制金额。
		query.Version = consumptionGroupCostVersion
	}
	revisions, err := readStatisticsRevisions(ctx, s.client, query.Project, query.Start, query.End, query.Filter.Dimension)
	if err != nil {
		return nil, err
	}
	var hours []consumptionHour
	var keys []string
	for start := query.Start; start.Before(query.End); {
		end := start.UTC().Truncate(time.Hour).Add(time.Hour)
		if end.After(query.End) {
			end = query.End
		}
		part := query
		part.Start, part.End = start, end
		// Dates, search and selected groups belong to the presentation layer.
		part.Filter.StartDate, part.Filter.EndDate = nil, nil
		bytes, err := json.Marshal(part)
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%x", sha256.Sum256(append([]byte("consumption-hour:v1:"), bytes...)))
		hours = append(hours, consumptionHour{key: key, start: start, end: end, version: statisticsFingerprint(revisions, start, end, query.Version)})
		keys = append(keys, key)
		start = end
	}
	fields := []string{consumptionsnapshot.FieldID, consumptionsnapshot.FieldCacheKey, consumptionsnapshot.FieldFingerprint, consumptionsnapshot.FieldRequestedAt}
	if withPayload {
		fields = append(fields, consumptionsnapshot.FieldPayload)
	}
	stored, err := s.client.ConsumptionSnapshot.Query().Where(consumptionsnapshot.CacheKeyIn(keys...)).Select(fields...).All(ctx)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]*ent.ConsumptionSnapshot, len(stored))
	for _, row := range stored {
		byKey[row.CacheKey] = row
	}
	for i := range hours {
		hours[i].stored = byKey[hours[i].key]
	}
	return hours, nil
}

func (s *ConsumptionService) prepareConsumptionHours(ctx context.Context, query consumptionDayQuery, job *ent.ConsumptionSnapshot) error {
	version, err := s.consumptionFingerprint(ctx, query)
	if err != nil || len(job.Payload) > 0 && version == job.Fingerprint {
		return err
	}
	hours, err := s.consumptionHours(ctx, query, false)
	if err != nil {
		return err
	}
	// The active hour is read only in the final daily snapshot. Preparing it
	// separately repeats its aggregation when another bill arrives. Historical
	// and future hours retain the existing batch preparation and checkpoints.
	// 每次领取先提交一个缺失小时。即使高峰时段让后续批次超时，下次也能从断点继续。
	batchSize := 1
	preparedAt := time.Now()
	for i := 0; i < len(hours); {
		if hours[i].current() || hours[i].active(preparedAt) {
			i++
			continue
		}
		end := i + 1
		for end < len(hours) && end-i < batchSize && !hours[end].current() && !hours[end].active(preparedAt) {
			end++
		}
		part := query
		part.Start, part.End = hours[i].start, hours[end-1].end
		_, err := readStatisticsSnapshot(ctx, s.client, false, func(client *ent.Client) (bool, error) {
			reader := *s
			reader.client = client
			batch, err := reader.consumptionHours(ctx, part, false)
			if err != nil {
				return false, err
			}
			return true, reader.prepareHourBatch(ctx, part, batch)
		})
		if err != nil {
			return err
		}
		batchSize = min(2*batchSize, 6)
		// 历史渠道榜首次计算先保存一小时，再一次读取剩余时段。若大批次超时，
		// 下次领取会保留首小时，并沿用小批次逐步提交。
		if i == 0 && job.LeaseToken == "" && len(job.Payload) == 0 && query.Filter.Dimension == ConsumptionDimensionChannel && !query.End.After(time.Now()) {
			batchSize = len(hours)
		}
		i = end
	}
	return nil
}

func (h consumptionHour) current() bool {
	return h.stored != nil && h.stored.Fingerprint == h.version
}

func (h consumptionHour) active(at time.Time) bool {
	return !h.start.After(at) && h.end.After(at)
}

func (s *ConsumptionService) prepareHourBatch(ctx context.Context, query consumptionDayQuery, hours []consumptionHour) error {
	var writes []*ent.ConsumptionSnapshotCreate
	for i := 0; i < len(hours); {
		if hours[i].current() {
			i++
			continue
		}
		end := i + 1
		for end < len(hours) && !hours[end].current() {
			end++
		}
		filter := consumptionHourlyFilter(query.Filter)
		filter.groupByHour = end-i > 1
		facts, err := s.queryGroupsFactsSnapshot(ctx, query.Project, filter, &hours[i].start, hours[end-1].end)
		if err != nil {
			return err
		}
		payloads := splitConsumptionHours(facts)
		for _, hour := range hours[i:end] {
			var bucket int64
			if filter.groupByHour {
				bucket = hour.start.Truncate(time.Hour).Unix() / 3600
			}
			write, err := s.consumptionHourWrite(query.Project, hour, rangeGroup(payloads, bucket))
			if err != nil {
				return err
			}
			writes = append(writes, write)
		}
		i = end
	}
	if len(writes) == 0 {
		return nil
	}
	return s.client.ConsumptionSnapshot.CreateBulk(writes...).OnConflictColumns(consumptionsnapshot.FieldCacheKey).UpdateNewValues().Exec(ctx)
}

func splitConsumptionHours(facts *consumptionFacts) map[int64]*consumptionHourPayload {
	payloads := make(map[int64]*consumptionHourPayload)
	for _, row := range facts.rows {
		payload := rangeGroup(payloads, row.HourBucket)
		row.HourBucket = 0
		payload.Rows = append(payload.Rows, row)
	}
	for _, row := range facts.attempts {
		payload := rangeGroup(payloads, row.HourBucket)
		row.HourBucket = 0
		payload.Attempts = append(payload.Attempts, row)
	}
	for _, row := range facts.cache {
		payload := rangeGroup(payloads, row.HourBucket)
		row.HourBucket = 0
		payload.Cache = append(payload.Cache, row)
	}
	return payloads
}

func (s *ConsumptionService) readConsumptionHour(ctx context.Context, query consumptionDayQuery, hour consumptionHour) (*consumptionHourPayload, error) {
	if hour.current() {
		var payload consumptionHourPayload
		if err := json.Unmarshal(hour.stored.Payload, &payload); err != nil {
			return nil, fmt.Errorf("decode consumption hour: %w", err)
		}
		if !query.Filter.exactGroupCost() || !slices.ContainsFunc(payload.Rows, func(row consumptionGroup) bool { return row.ExactCost == nil }) {
			return &payload, nil
		}
	}
	facts, err := s.queryGroupsFactsSnapshot(ctx, query.Project, consumptionHourlyFilter(query.Filter), &hour.start, hour.end)
	if err != nil {
		return nil, err
	}
	payload := &consumptionHourPayload{Rows: facts.rows, Attempts: facts.attempts, Cache: facts.cache}
	write, err := s.consumptionHourWrite(query.Project, hour, payload)
	if err != nil {
		return nil, err
	}
	return payload, write.OnConflictColumns(consumptionsnapshot.FieldCacheKey).UpdateNewValues().Exec(ctx)
}

func (s *ConsumptionService) consumptionHourWrite(project int, hour consumptionHour, payload *consumptionHourPayload) (*ent.ConsumptionSnapshotCreate, error) {
	bytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	return s.client.ConsumptionSnapshot.Create().SetCacheKey(hour.key).SetProjectID(project).
		SetRangeStart(hour.start).SetRangeEnd(hour.end).SetGeneratedAt(now).SetRequestedAt(now).SetCheckedAt(now).SetLeaseUntil(now).
		SetPayload(bytes).SetFingerprint(hour.version).SetSourceVersion(hour.version).SetSnapshotVersion(hour.version).
		SetPending(false), nil
}

// Called within the final repeatable-read transaction. Cached hours are only
// reused when their source revision matches that same snapshot. Corrections
// since preparation recompute their affected hour, not the entire day.
func (s *ConsumptionService) consumptionHourlyFacts(ctx context.Context, query consumptionDayQuery) (*consumptionFacts, error) {
	hours, err := s.consumptionHours(ctx, query, true)
	if err != nil {
		return nil, err
	}
	parts := make([]*consumptionHourPayload, 0, len(hours))
	var touch []int
	for _, hour := range hours {
		part, err := s.readConsumptionHour(ctx, query, hour)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
		if hour.stored != nil && time.Since(hour.stored.RequestedAt) > 24*time.Hour {
			touch = append(touch, hour.stored.ID)
		}
	}
	if len(touch) > 0 {
		if err := s.client.ConsumptionSnapshot.Update().Where(consumptionsnapshot.IDIn(touch...)).SetRequestedAt(time.Now().UTC()).Exec(ctx); err != nil {
			return nil, err
		}
	}
	facts := mergeConsumptionHours(parts)
	if query.Filter.Dimension != ConsumptionDimensionChannel {
		facts.rows, err = projectConsumptionKeys(ctx, s.client, query.Project, query.Filter, facts.rows)
	}
	return facts, err
}

func mergeConsumptionHours(parts []*consumptionHourPayload) *consumptionFacts {
	result := &consumptionFacts{}
	parents := map[int]*consumptionBillingTotals{}
	type cacheKey struct {
		channel    int
		model, ttl string
	}
	cache := map[cacheKey]consumptionCacheGroup{}
	for _, part := range parts {
		seen := map[int]bool{}
		for _, row := range part.Rows {
			if row.ChannelTotal == nil || seen[row.EntityID] {
				continue
			}
			seen[row.EntityID] = true
			if parents[row.EntityID] == nil {
				parents[row.EntityID] = &consumptionBillingTotals{}
			}
			p := row.ChannelTotal
			parents[row.EntityID].add(consumptionGroup{PricedRequests: p.PricedRequests, PricedCost: p.PricedCost,
				TokenPricedRequests: p.TokenPricedRequests, TokenPricedCost: p.TokenPricedCost, PricedTokens: p.PricedTokens,
				UnpricedRequests: p.UnpricedRequests, CacheRequests: p.CacheRequests})
		}
		result.rows = mergeConsumptionGroups(result.rows, part.Rows)
		result.attempts = mergeConsumptionGroups(result.attempts, part.Attempts)
		for _, group := range part.Cache {
			key := cacheKey{group.ChannelID, group.Model, group.TTL}
			value := cache[key]
			value.ChannelID, value.Model, value.TTL = group.ChannelID, group.Model, group.TTL
			value.add(group)
			cache[key] = value
		}
	}
	for i := range result.rows {
		result.rows[i].ChannelTotal = parents[result.rows[i].EntityID]
	}
	for _, group := range cache {
		result.cache = append(result.cache, group)
	}
	return result
}
