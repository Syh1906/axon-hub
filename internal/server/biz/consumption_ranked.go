package biz

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

type consumptionRanking struct {
	result *ConsumptionResult
	until  time.Time
}

func (s *ConsumptionService) cachedRanking(key string) *ConsumptionResult {
	value, ok := s.rankings.Get(key)
	if ok && value.until.After(time.Now()) {
		return value.result
	}
	return nil
}

// 长日期范围只向浏览器发送期间排名。翻页固定到首次读取的修订，避免新账目移动已显示的行。
func (s *ConsumptionService) RankedPage(ctx context.Context, input ConsumptionFilter, projectUsage bool, offset int, revision, order *string, descending bool, providers []string, asOf *time.Time) (*ConsumptionRankedPage, error) {
	if offset < 0 || (offset > 0 && revision == nil) {
		return nil, fmt.Errorf("invalid consumption page offset")
	}
	if input.Period == ConsumptionPeriodAll && revision == nil && asOf != nil && !asOf.After(time.Unix(1, 0)) {
		// Older nodes used Unix 0 or 1 second for an unpublished scope. Neither
		// is a historical snapshot that can complete as an empty ALL.
		asOf = nil
	}
	if s.usesConsumptionRollup(input, projectUsage) {
		return s.readAllConsumptionRanking(ctx, input, projectUsage, revision, order, descending, providers, asOf, offset, consumptionRankPageSize, false)
	}
	ordered, resolved, err := s.orderedRanking(ctx, input, projectUsage, revision, order, descending, providers, asOf)
	if err != nil {
		return nil, err
	}
	if ordered == nil {
		return &ConsumptionRankedPage{Pending: true, ResolvedAt: resolved}, nil
	}
	page, err := consumptionRankWindow(ordered, input.Dimension, offset)
	if err == nil {
		page.ResolvedAt = resolved
		page.Result.ResolvedAt = resolved
		if input.Period == ConsumptionPeriodAll {
			page.Result.RangeEnd = resolved
		}
	}
	return page, err
}

func (s *ConsumptionService) orderedRanking(ctx context.Context, input ConsumptionFilter, projectUsage bool, revision, order *string, descending bool, providers []string, asOf *time.Time) (*ConsumptionResult, time.Time, error) {
	var project int
	var err error
	view := "leaderboard"
	if projectUsage {
		view = "usage"
		project, err = usageStatisticsProjectID(ctx, input)
	} else {
		project, err = leaderboardProjectID(ctx, input)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if input.Period == ConsumptionPeriodAll && revision != nil && !strings.HasPrefix(*revision, consumptionDailyRevisionPrefix) {
		return nil, time.Time{}, ErrRankingChanged
	}
	if input.Period == ConsumptionPeriodAll && revision == nil && !s.config.PauseRollupMaintenance {
		s.registerConsumptionRollupReadScope(ctx, project, input)
	}
	filter := input
	filter.AllowRankedPage = false
	if input.Dimension == ConsumptionDimensionChannel || input.Dimension == ConsumptionDimensionAPIKeyGroup || input.Dimension == ConsumptionDimensionModel {
		filter.Search = nil
	}
	if input.Dimension == ConsumptionDimensionAPIKeyGroup {
		filter.GroupRef = nil
	}
	scope, err := json.Marshal([]any{view, project, filter})
	if err != nil {
		return nil, time.Time{}, err
	}
	prefix := fmt.Sprintf("consumption:ranked:v1:%x:", sha256.Sum256(scope))
	if asOf != nil && asOf.After(time.Now().Add(time.Second)) {
		return nil, time.Time{}, fmt.Errorf("invalid consumption snapshot time")
	}
	var result *ConsumptionResult
	if revision != nil && (len(*revision) == 64 || input.Period == ConsumptionPeriodAll) {
		result = s.cachedRanking(prefix + *revision)
	}
	if result == nil {
		manifest := filter
		manifest.revisionsOnly = true
		var first *ConsumptionSlicePage
		var states []*ConsumptionSliceRevision
		var cursor *time.Time
		// 只有首次取榜可以等待月榜就绪，翻页和导出仍按指定版本核对。
		wait := revision == nil
		for {
			page, err := s.readSlices(ctx, manifest, cursor, nil, asOf, false, view, wait)
			if err != nil {
				return nil, time.Time{}, err
			}
			if first == nil {
				first = page
				asOf = &page.ResolvedAt
				if filter.Period == ConsumptionPeriodAll && len(page.Days) > 0 {
					manifest.historyStart = &page.Days[0].Start
				}
			}
			if page.Pending {
				return nil, *asOf, nil
			}
			states = append(states, page.Days...)
			cursor = page.Next
			if cursor == nil {
				break
			}
		}
		if first.Next != nil {
			check, err := s.ReadSlices(ctx, filter, nil, states, asOf, true, view)
			if err != nil {
				return nil, time.Time{}, err
			}
			if check.Pending {
				return nil, *asOf, nil
			}
		}
		var revisionEnd *time.Time
		if filter.Period != ConsumptionPeriodAll {
			revisionEnd = &first.RangeEnd
		}
		version, err := rankingRevision(first.Timezone, first.CurrencyCode, first.RangeStart, revisionEnd, states)
		if err != nil {
			return nil, time.Time{}, err
		}
		if filter.Period == ConsumptionPeriodAll {
			version = consumptionDailyRevisionPrefix + version
		}
		if revision != nil && *revision != version {
			return nil, time.Time{}, ErrRankingChanged
		}
		key := prefix + version
		result, err = s.sharedQuery(ctx, key, func(ctx context.Context) (*ConsumptionResult, error) {
			if cached := s.cachedRanking(key); cached != nil {
				return cached, nil
			}
			totals := newConsumptionRangeTotals()
			// 读取账目时重新定位首日，以发现清单生成后补录的更早记录。后续页复用本次起点。
			dataFilter := filter
			var after *time.Time
			pos := 0
			for {
				page, err := s.ReadSlices(ctx, dataFilter, after, nil, asOf, false, view)
				if err != nil {
					return nil, err
				}
				if page.Pending || page.Timezone != first.Timezone || page.CurrencyCode != first.CurrencyCode || !page.RangeEnd.Equal(first.RangeEnd) {
					return nil, nil
				}
				for _, day := range page.Days {
					if pos >= len(states) || !day.Start.Equal(states[pos].Start) || day.Revision != states[pos].Revision {
						return nil, nil
					}
					pos++
				}
				for _, d := range page.Slices {
					totals.add(d)
				}
				dataFilter.historyStart = manifest.historyStart
				after = page.Next
				if after == nil {
					break
				}
			}
			if pos != len(states) {
				return nil, nil
			}
			value := totals.finish(filter, first, version)
			s.rankings.Add(key, consumptionRanking{value, time.Now().Add(5 * time.Minute)})
			return value, nil
		})
		if err != nil {
			return nil, time.Time{}, err
		}
		if result == nil {
			return nil, *asOf, nil
		}
	}
	var ordered *ConsumptionResult
	var orderKey string
	if order != nil || input.Search != nil || input.GroupRef != nil {
		params, err := json.Marshal([]any{input.Search, input.GroupRef, providers, order, descending})
		if err != nil {
			return nil, time.Time{}, err
		}
		orderKey = fmt.Sprintf("%s%s:order:%x", prefix, result.Revision, sha256.Sum256(params))
		ordered = s.cachedRanking(orderKey)
	}
	if ordered == nil {
		ordered, err = orderConsumptionRanking(result, input, providers, order, descending)
		if err != nil {
			return nil, time.Time{}, err
		}
		if orderKey != "" && max(len(ordered.Entries), len(ordered.ModelEntries)) > consumptionRankPageSize {
			s.rankings.Add(orderKey, consumptionRanking{ordered, time.Now().Add(5 * time.Minute)})
		}
	}
	if asOf != nil {
		return ordered, *asOf, nil
	}
	return ordered, ordered.ResolvedAt, nil
}

func rankingRevision(timezone, currency string, start, end *time.Time, days []*ConsumptionSliceRevision) (string, error) {
	b, err := json.Marshal([]any{timezone, currency, start, end, days})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

const consumptionRankPageSize = 64

const (
	consumptionDailyRevisionPrefix  = "daily:"
	consumptionRollupRevisionPrefix = "rollup:"
)

func orderConsumptionRanking(full *ConsumptionResult, input ConsumptionFilter, providers []string, order *string, descending bool) (*ConsumptionResult, error) {
	out := *full
	search := ""
	var lower cases.Caser
	if input.Search != nil {
		// 与浏览器 trim().toLowerCase() 一致，包括会转成多个字符的名称。
		lower = cases.Lower(language.Und)
		search = lower.String(strings.TrimFunc(*input.Search, func(r rune) bool {
			return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
		}))
	}
	match := func(value string) bool { return search == "" || strings.Contains(lower.String(value), search) }
	if (input.Dimension == ConsumptionDimensionAPIKeyGroup && (search != "" || input.GroupRef != nil)) || (input.Dimension == ConsumptionDimensionChannel && search != "") {
		out.Entries = nil
		for _, entry := range full.Entries {
			if input.Dimension == ConsumptionDimensionAPIKeyGroup && ((input.GroupRef != nil && entry.ID.ID != *input.GroupRef) || !match(entry.Name)) {
				continue
			}
			if input.Dimension == ConsumptionDimensionChannel && !match(entry.Name) && !match(entry.ChannelProvider) && !slices.Contains(providers, entry.ChannelProvider) && !slices.ContainsFunc(entry.ChannelTags, match) {
				continue
			}
			out.Entries = append(out.Entries, entry)
		}
	}
	if input.Dimension == ConsumptionDimensionModel && search != "" {
		out.ModelEntries = nil
		for _, model := range full.ModelEntries {
			if match(model.Model) {
				out.ModelEntries = append(out.ModelEntries, model)
			}
		}
	}
	if order != nil {
		out.Entries = slices.Clone(out.Entries)
		out.ModelEntries = slices.Clone(out.ModelEntries)
		if _, ok := (ConsumptionMetrics{}).RankingMetric(*order); !ok {
			return nil, fmt.Errorf("unknown consumption sort field")
		}
		compare := func(a, b ConsumptionMetrics) int {
			left, _ := a.RankingMetric(*order)
			right, _ := b.RankingMetric(*order)
			if left == nil || right == nil {
				if left == right {
					return 0
				}
				if left == nil {
					return 1
				}
				return -1
			}
			result := cmp.Compare(*left, *right)
			if descending {
				return -result
			}
			return result
		}
		slices.SortStableFunc(out.Entries, func(a, b *ConsumptionEntry) int { return compare(a.Metrics, b.Metrics) })
		slices.SortStableFunc(out.ModelEntries, func(a, b *ConsumptionModel) int { return compare(a.Metrics, b.Metrics) })
	}
	return &out, nil
}

func consumptionRankWindow(full *ConsumptionResult, dimension ConsumptionDimension, offset int) (*ConsumptionRankedPage, error) {
	out := *full
	total := len(out.Entries)
	if dimension == ConsumptionDimensionModel {
		total = len(out.ModelEntries)
	}
	if offset > total {
		return nil, fmt.Errorf("invalid consumption rank offset")
	}
	end := offset + min(consumptionRankPageSize, total-offset)
	if dimension == ConsumptionDimensionModel {
		out.ModelEntries = out.ModelEntries[offset:end]
	} else {
		out.Entries = out.Entries[offset:end]
	}
	page := &ConsumptionRankedPage{TotalCount: total, Result: &out, ResolvedAt: out.ResolvedAt}
	if end < total {
		page.NextOffset = &end
	}
	return page, nil
}

func (m ConsumptionMetrics) RankingMetric(key string) (*float64, bool) {
	switch key {
	case "requestCount":
		return new(float64(m.RequestCount)), true
	case "totalTokens":
		return new(float64(m.TotalTokens)), true
	case "totalCost":
		return &m.TotalCost, true
	case "channelCost":
		return m.ChannelCost, true
	case "billedCost":
		return m.BilledCost, true
	case "cacheRequests":
		return new(float64(m.CacheRequests)), true
	case "cacheReadTokens":
		return new(float64(m.CacheReadTokens)), true
	case "cacheInputTokens":
		return new(float64(m.CacheInputTokens)), true
	case "cacheHitRate":
		return m.CacheHitRate, true
	case "cacheCoefficient":
		if m.CacheCoefficient == nil {
			return nil, true
		}
		return new(float64(*m.CacheCoefficient)), true
	case "avgCostPerRequest":
		return m.AvgCostPerRequest, true
	case "avgCostPerMillionTokens":
		return m.AvgCostPerMillionTokens, true
	case "avgFirstTokenMs":
		return m.AvgFirstTokenMs, true
	case "avgTokensPerSecond":
		return m.AvgTokensPerSecond, true
	case "successRate":
		return m.SuccessRate, true
	default:
		return nil, false
	}
}
