package biz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eko/gocache/lib/v4/store"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/statisticsrevision"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

type ConsumptionService struct {
	*AbstractService
	client     *ent.Client
	system     *SystemService
	config     ConsumptionConfig
	cache      xcache.Cache[*ConsumptionResult]
	flight     *consumptionFlight
	worker     *sync.Mutex
	demand     *atomic.Int64
	foreground *consumptionWritePressure
	ready      *consumptionNotifications
	rankings   *lru.Cache[string, consumptionRanking]
	rollups    *consumptionRollupScheduler
}

func NewConsumptionService(client *ent.Client, system *SystemService, config xcache.Config, consumption ConsumptionConfig) *ConsumptionService {
	client.EnableStatisticsTransactions()
	s := &ConsumptionService{AbstractService: &AbstractService{db: client}, client: client, system: system, config: consumption, cache: xcache.NewFromConfig[*ConsumptionResult](config), flight: &consumptionFlight{}, worker: &sync.Mutex{}}
	s.rankings, _ = lru.New[string, consumptionRanking](8)
	s.demand = &atomic.Int64{}
	s.foreground = &consumptionWritePressure{}
	s.rollups = newConsumptionRollupScheduler()
	s.ready = &consumptionNotifications{waiting: map[string]*consumptionWait{}}
	client.Use(s.snapshotInvalidation)
	return s
}

func (s *ConsumptionService) Leaderboard(ctx context.Context, input ConsumptionFilter) (*ConsumptionResult, error) {
	projectID, err := leaderboardProjectID(ctx, input)
	if err != nil {
		return nil, err
	}
	return s.query(ctx, input, "leaderboard", projectID)
}

func leaderboardProjectID(ctx context.Context, input ConsumptionFilter) (int, error) {
	if err := requireLeaderboardReader(ctx); err != nil {
		return 0, err
	}
	projectID := 0
	if input.ProjectID != nil {
		if input.ProjectID.Type != ent.TypeProject || input.ProjectID.ID <= 0 {
			return 0, fmt.Errorf("invalid project ID")
		}
		projectID = input.ProjectID.ID
	}
	return projectID, nil
}

func requireLeaderboardReader(ctx context.Context) error {
	user, ok := contexts.GetUser(ctx)
	if !ok || user == nil || !scopes.HasSystemScope(user, scopes.ScopeReadLeaderboard) {
		return ErrLeaderboardPermission
	}
	return nil
}

func (s *ConsumptionService) Projects(ctx context.Context) ([]*ConsumptionProject, error) {
	if err := requireLeaderboardReader(ctx); err != nil {
		return nil, err
	}
	return authz.RunWithSystemBypass(ctx, "consumption-project-options", func(ctx context.Context) ([]*ConsumptionProject, error) {
		projects, err := s.client.Project.Query().Select("id", "name").All(ctx)
		if err != nil {
			return nil, err
		}
		result := make([]*ConsumptionProject, 0, len(projects))
		for _, project := range projects {
			result = append(result, &ConsumptionProject{ID: objects.GUID{Type: ent.TypeProject, ID: project.ID}, Name: project.Name})
		}
		return result, nil
	})
}

// UsageStatistics reports only the current project for authorized request readers.
func (s *ConsumptionService) UsageStatistics(ctx context.Context, input ConsumptionFilter) (*ConsumptionResult, error) {
	projectID, err := usageStatisticsProjectID(ctx, input)
	if err != nil {
		return nil, err
	}
	return s.query(ctx, input, "usage", projectID)
}

func usageStatisticsProjectID(ctx context.Context, input ConsumptionFilter) (int, error) {
	user, ok := contexts.GetUser(ctx)
	if !ok || user == nil {
		return 0, fmt.Errorf("usage statistics requires an authenticated user")
	}
	projectID, ok := contexts.GetProjectID(ctx)
	if !ok || projectID <= 0 {
		return 0, fmt.Errorf("project context is required")
	}
	if err := authz.RequireScope(ctx, scopes.ScopeReadRequests); err != nil {
		return 0, err
	}
	if input.Dimension == ConsumptionDimensionChannel || input.Metric != ConsumptionMetricCost {
		return 0, fmt.Errorf("usage statistics supports user, API key, API key group and model cost summaries")
	}
	if input.ProjectID != nil && (input.ProjectID.Type != ent.TypeProject || input.ProjectID.ID != projectID) {
		return 0, fmt.Errorf("usage statistics project must match the current project")
	}
	return projectID, nil
}

func (s *ConsumptionService) query(ctx context.Context, input ConsumptionFilter, view string, projectID int) (*ConsumptionResult, error) {
	return s.queryWithFacts(ctx, input, view, projectID, nil)
}

func (s *ConsumptionService) queryWithFacts(ctx context.Context, input ConsumptionFilter, view string, projectID int, prepared *consumptionFacts) (*ConsumptionResult, error) {
	if _, err := consumptionEnum(string(input.Dimension), "USER", "API_KEY", "API_KEY_GROUP", "CHANNEL", "MODEL"); err != nil {
		return nil, err
	}
	if _, err := consumptionEnum(string(input.Metric), "COST", "CACHE"); err != nil {
		return nil, err
	}
	if input.Search != nil {
		search := strings.TrimSpace(*input.Search)
		input.Search = &search
	}

	// Authorization is checked before the cache and this narrowly scoped read.
	// Usage is project-scoped. The admin leaderboard ignores ambient project context.
	return authz.RunAsHost(ctx, s.client, "consumption-project-query", func(ctx context.Context) (*ConsumptionResult, error) {
		if view == managedGroupMonthView {
			// 移组后必须从主库读取缓存版本和费用，避免从库延迟导致沿用旧分组的金额。
			ctx = contexts.WithPrimaryRead(ctx)
		}
		settings, err := s.system.GeneralSettings(ctx)
		if err != nil {
			return nil, err
		}
		location := s.system.TimeLocation(ctx)
		now := time.Now()
		start, end, err := consumptionRange(input, now, location)
		if err != nil {
			return nil, err
		}
		keyRevision := ""
		if !input.Uncached && view == managedGroupMonthView {
			// 分组修订号随移组事务一起提交，即使两次写入的更新时间相同也能区分。
			revision, err := s.client.StatisticsRevision.Query().Where(
				statisticsrevision.ProjectIDEQ(projectID), statisticsrevision.OccurredAtEQ(time.Unix(0, 0).UTC()),
			).Only(ctx)
			if err != nil && !ent.IsNotFound(err) {
				return nil, err
			}
			if revision != nil {
				keyRevision = dimensionMetadataVersion(revision, input.Dimension)
			}
		} else if !input.Uncached && (input.Dimension == ConsumptionDimensionAPIKey || input.Dimension == ConsumptionDimensionAPIKeyGroup) {
			keysQuery := s.client.APIKey.Query()
			groupsQuery := s.client.APIKeyGroup.Query()
			if projectID > 0 {
				keysQuery.Where(apikey.ProjectIDEQ(projectID))
				groupsQuery.Where(apikeygroup.ProjectIDEQ(projectID))
			}
			latestKey, err := keysQuery.Select(apikey.FieldID, apikey.FieldUpdatedAt).Order(ent.Desc(apikey.FieldUpdatedAt)).First(schematype.SkipSoftDelete(ctx))
			if err != nil && !ent.IsNotFound(err) {
				return nil, err
			}
			latestGroup, err := groupsQuery.Select(apikeygroup.FieldID, apikeygroup.FieldUpdatedAt).Order(ent.Desc(apikeygroup.FieldUpdatedAt)).First(ctx)
			if err != nil && !ent.IsNotFound(err) {
				return nil, err
			}
			if latestKey != nil {
				keyRevision += latestKey.UpdatedAt.Format(time.RFC3339Nano)
			}
			if latestGroup != nil {
				keyRevision += latestGroup.UpdatedAt.Format(time.RFC3339Nano)
			}
		}
		keyInput, err := json.Marshal(struct {
			Project                       int
			View, Day, Timezone, Currency string
			Filter                        ConsumptionFilter
		}{projectID, view, now.In(location).Format("2006-01-02"), location.String(), settings.CurrencyCode, input})
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("consumption:v9:%x:%s", sha256.Sum256(keyInput), keyRevision)
		if input.Dimension == ConsumptionDimensionChannel {
			key += fmt.Sprintf(":channel-v%d", consumptionVersion(input))
		} else if input.exactGroupCost() {
			key += fmt.Sprintf(":group-cost-v%d", consumptionVersion(input))
		} else if input.Metric == ConsumptionMetricCost {
			key += ":channel-cost-v1"
		}
		if !input.Uncached {
			if result, err := s.cache.Get(ctx, key); err == nil && result != nil {
				return s.withChannelIdentity(ctx, input, result)
			}
		}
		compute := func(ctx context.Context) (*ConsumptionResult, error) {
			if !input.Uncached {
				if cached, err := s.cache.Get(ctx, key); err == nil && cached != nil {
					return cached, nil
				}
			}
			facts := prepared
			var err error
			if facts == nil {
				switch {
				case view == managedGroupMonthView:
					today := consumptionDateStart(now.In(location), location)
					facts, err = s.groupMonthFacts(ctx, projectID, input, start.In(location), today, end, settings.CurrencyCode)
				case input.DailySnapshot:
					// 日期 worker 已开启包含指纹与所有显示字段的读取事务。
					facts, err = s.queryGroupsFactsSnapshot(ctx, projectID, input, start, end)
				default:
					facts, err = s.queryGroupsFacts(ctx, projectID, input, start, end)
				}
				if err != nil {
					return nil, err
				}
			}
			rows := facts.rows
			entries := make([]*ConsumptionEntry, 0)
			modelEntries := make([]*ConsumptionModel, 0)
			if input.Dimension == ConsumptionDimensionModel {
				for _, row := range rows {
					modelEntries = append(modelEntries, &ConsumptionModel{Model: row.Model, Metrics: row.metrics()})
				}
				sortConsumptionModels(modelEntries, input)
			} else {
				entries = consumptionEntries(rows, input)
			}
			if input.Dimension == ConsumptionDimensionAPIKeyGroup && projectID == 0 && len(entries) > 0 {
				ids := make([]int, 0, len(entries))
				for _, entry := range entries {
					ids = append(ids, entry.ID.ID)
				}
				groups, err := s.client.APIKeyGroup.Query().Where(apikeygroup.IDIn(ids...)).
					WithProject(func(q *ent.ProjectQuery) { q.Select(project.FieldName) }).All(ctx)
				if err != nil {
					return nil, err
				}
				labels := make(map[int]string, len(groups))
				for _, group := range groups {
					labels[group.ID] = group.Name + " · " + group.Edges.Project.Name
				}
				for _, entry := range entries {
					entry.Name = labels[entry.ID.ID]
				}
			}
			if input.Dimension == ConsumptionDimensionAPIKey {
				ids := make([]int, 0, len(entries))
				for _, entry := range entries {
					ids = append(ids, entry.ID.ID)
				}
				if len(ids) > 0 {
					keys, err := s.client.APIKey.Query().Where(apikey.IDIn(ids...)).
						Select(apikey.FieldID, apikey.FieldName, apikey.FieldUserID, apikey.FieldProjectID, apikey.FieldGroupRef).All(schematype.SkipSoftDelete(ctx))
					if err != nil {
						return nil, err
					}
					labels, err := APIKeyLabels(ctx, s.client, keys)
					if err != nil {
						return nil, err
					}
					for _, entry := range entries {
						entry.Name = labels[entry.ID.ID]
					}
				}
			}
			if input.Dimension == ConsumptionDimensionChannel && !input.DailySnapshot {
				if err := s.attachCacheCoefficients(ctx, projectID, start, end, entries); err != nil {
					return nil, err
				}
			}
			sortConsumptionEntries(entries, input)
			result := &ConsumptionResult{Entries: entries, ModelEntries: modelEntries, GeneratedAt: now, ResolvedAt: now, RangeStart: start, RangeEnd: end, Timezone: location.String(), CurrencyCode: settings.CurrencyCode}
			if input.DailySnapshot && input.exactGroupCost() {
				result.GroupCosts = make(map[int]decimal.Decimal, len(entries))
				for _, row := range rows {
					result.GroupCosts[row.EntityID] = result.GroupCosts[row.EntityID].Add(*row.ExactCost)
				}
			}
			for _, sample := range facts.cache {
				result.CacheSamples = append(result.CacheSamples, &ConsumptionCacheSample{ChannelID: objects.GUID{Type: ent.TypeChannel, ID: sample.ChannelID}, Model: sample.Model, Samples: sample.Samples, Eligible: sample.Eligible, Theoretical: sample.Theoretical, Observed: sample.Observed})
			}
			for _, sample := range facts.attempts {
				result.PerformanceSamples = append(result.PerformanceSamples, &ConsumptionPerformanceSample{ChannelID: objects.GUID{Type: ent.TypeChannel, ID: sample.EntityID}, Name: sample.Name, Model: sample.Model, Metrics: sample.metrics()})
			}
			if !input.Uncached {
				_ = s.cache.Set(ctx, key, result, store.WithExpiration(time.Minute))
			}
			return result, nil
		}
		var result *ConsumptionResult
		if input.DailySnapshot {
			result, err = compute(ctx)
		} else {
			result, err = s.sharedQuery(ctx, key, compute)
		}
		if err != nil {
			return nil, err
		}
		return s.withChannelIdentity(ctx, input, result)
	})
}

// 只有最后一位等待者离开，才取消共享计算。
func (s *ConsumptionService) sharedQuery(ctx context.Context, key string, compute func(context.Context) (*ConsumptionResult, error)) (*ConsumptionResult, error) {
	return s.flight.do(ctx, key, compute)
}
