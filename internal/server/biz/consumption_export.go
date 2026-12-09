package biz

import (
	"context"
	"errors"
	"strings"
	"time"
)

var (
	ErrLeaderboardPermission = errors.New("permission denied: read_leaderboard is required")
	ErrRankingChanged        = errors.New("consumption ranking changed; refresh the table")
	ErrRankingPending        = errors.New("consumption ranking is being prepared")
	ErrExportTooLarge        = errors.New("too many rows for one workbook")
)

// 按日合计的页面带回各日版本，分批显示的页面带回整榜版本。
type RankingSnapshot struct {
	Revision string
	Days     []*ConsumptionSliceRevision
	Currency string
	Timezone string
	AsOf     time.Time
}

func (s RankingSnapshot) version(filter ConsumptionFilter) (string, error) {
	if s.AsOf.IsZero() {
		return "", ErrRankingChanged
	}
	if filter.Period == ConsumptionPeriodAll {
		for _, prefix := range []string{consumptionDailyRevisionPrefix, consumptionRollupRevisionPrefix} {
			if strings.HasPrefix(s.Revision, prefix) && len(s.Revision) == len(prefix)+64 {
				return s.Revision, nil
			}
		}
	}
	if len(s.Revision) == 64 {
		return s.Revision, nil
	}
	if len(s.Days) == 0 || filter.Period == ConsumptionPeriodAll {
		return "", ErrRankingChanged
	}
	for i, d := range s.Days {
		if d == nil || d.Revision == "" || (i > 0 && !d.Start.After(s.Days[i-1].Start)) {
			return "", ErrRankingChanged
		}
	}
	location, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return "", ErrRankingChanged
	}
	start, end, err := consumptionRange(filter, s.AsOf, location)
	if err != nil {
		return "", err
	}
	return rankingRevision(s.Timezone, s.Currency, start, &end, s.Days)
}

const MaxLeaderboardExportRows = 50_000

// ExportRanking 导出页面选定的榜单版本；截取前 N 名时保留缓存中的完整排名。
func (s *ConsumptionService) ExportRanking(ctx context.Context, filter ConsumptionFilter, snapshot RankingSnapshot, sort *string, desc bool, providers []string, limit *int, details bool) (*ConsumptionResult, error) {
	version, err := snapshot.version(filter)
	if err != nil {
		return nil, err
	}
	filter.OmitPerformance = filter.Dimension != ConsumptionDimensionModel && !filter.channelCostRanking()
	if s.usesConsumptionRollup(filter, false) {
		size := MaxLeaderboardExportRows + 1
		if limit != nil {
			if *limit <= 0 {
				return nil, errors.New("limit must be positive")
			}
			size = min(size, *limit)
		}
		page, err := s.readAllConsumptionRanking(ctx, filter, false, &version, sort, desc, providers, &snapshot.AsOf, 0, size, true)
		if err != nil {
			return nil, err
		}
		if page.Pending {
			return nil, ErrRankingPending
		}
		if err := selectExportRows(page.Result, filter.Dimension, limit, details); err != nil {
			return nil, err
		}
		return page.Result, nil
	}
	result, at, err := s.orderedRanking(ctx, filter, false, &version, sort, desc, providers, &snapshot.AsOf)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, ErrRankingPending
	}
	copy := *result
	copy.ResolvedAt = at
	if filter.Period == ConsumptionPeriodAll {
		copy.RangeEnd = at
	}
	if err := selectExportRows(&copy, filter.Dimension, limit, details); err != nil {
		return nil, err
	}
	return &copy, nil
}

func selectExportRows(result *ConsumptionResult, dimension ConsumptionDimension, limit *int, details bool) error {
	count := len(result.Entries)
	if dimension == ConsumptionDimensionModel {
		count = len(result.ModelEntries)
	}
	if limit != nil {
		if *limit <= 0 {
			return errors.New("limit must be positive")
		}
		count = min(count, *limit)
	}
	if count > MaxLeaderboardExportRows {
		return ErrExportTooLarge
	}
	if dimension == ConsumptionDimensionModel {
		result.ModelEntries = result.ModelEntries[:count]
		return nil
	}
	result.Entries = result.Entries[:count]
	if details && count+result.ModelCount() > MaxLeaderboardExportRows {
		return ErrExportTooLarge
	}
	return nil
}

// ModelCount 只读取已选行的模型数，无需展开模型指标。
func (result *ConsumptionResult) ModelCount() int {
	count := 0
	for _, entry := range result.Entries {
		count += len(entry.Models)
	}
	return count
}
