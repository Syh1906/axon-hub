package biz

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eko/gocache/lib/v4/store"
	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
)

const (
	defaultCacheRetentionWindow        = 72 * time.Hour
	maxCacheRetentionWindow            = 30 * 24 * time.Hour
	defaultCacheRetentionLimit         = 200
	maxCacheRetentionLimit             = 1000
	defaultCacheRetentionMinPrompt     = 10000
	defaultCacheRetentionMinIdleSec    = 300
	defaultCacheRetentionMaxGapSec     = 7 * 24 * 3600 // 7 days
	defaultCacheRetentionMinHitRate    = 0.5
	defaultCacheRetentionMinValidCount = 20
	cacheRetentionMinInvalidations     = 5
	cacheRetentionTTLStepSec           = 300
	cacheRetentionCacheTTL             = 60 * time.Second
	cacheRetentionFlightTimeout        = 60 * time.Second
	cacheRetentionBatchSize            = 400
)

type retentionFlight struct {
	mu    sync.Mutex
	calls map[string]*retentionFlightCall
}

type retentionFlightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	value   *channelCacheRetentionCacheEntry
	err     error
}

// do deduplicates concurrent cold queries under an independent bounded context so one
// caller disconnecting never aborts other waiters, while each waiter can still cancel promptly.
func (g *retentionFlight) do(ctx context.Context, key string, compute func(context.Context) (*channelCacheRetentionCacheEntry, error)) (*channelCacheRetentionCacheEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*retentionFlightCall)
	}
	c := g.calls[key]
	if c == nil {
		shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheRetentionFlightTimeout)
		c = &retentionFlightCall{done: make(chan struct{}), cancel: cancel}
		g.calls[key] = c
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(shared, "channel cache retention query panicked", log.Any("panic", recovered))
					c.err = fmt.Errorf("compute channel cache retention stats: %v", recovered)
				}
				cancel()
				g.mu.Lock()
				if g.calls[key] == c {
					delete(g.calls, key)
				}
				close(c.done)
				g.mu.Unlock()
			}()
			c.value, c.err = compute(shared)
		}()
	}
	c.waiters++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		c.waiters--
		if c.waiters == 0 {
			if g.calls[key] == c {
				delete(g.calls, key)
			}
			c.cancel()
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return c.value, c.err
	}
}

type ChannelCacheRetentionService struct {
	client *ent.Client
	system *SystemService
	cache  xcache.Cache[*channelCacheRetentionCacheEntry]
	flight retentionFlight
	now    func() time.Time
}

type channelCacheRetentionCacheEntry struct {
	WindowStart          time.Time                         `json:"window_start"`
	WindowEnd            time.Time                         `json:"window_end"`
	RawDataAvailableFrom *time.Time                        `json:"raw_data_available_from,omitempty"`
	PartialRawCoverage   bool                              `json:"partial_raw_coverage"`
	Items                []*ChannelModelCacheRetentionStat `json:"items"`
}

func NewChannelCacheRetentionService(client *ent.Client, system *SystemService, config xcache.Config) *ChannelCacheRetentionService {
	return &ChannelCacheRetentionService{
		client: client,
		system: system,
		cache:  xcache.NewFromConfig[*channelCacheRetentionCacheEntry](config),
		now:    time.Now,
	}
}

func defaultChannelModelCacheRetentionRule() *ChannelModelCacheRetentionRule {
	return &ChannelModelCacheRetentionRule{
		MinPromptTokens: defaultCacheRetentionMinPrompt,
		MinIdleSeconds:  defaultCacheRetentionMinIdleSec,
		MaxGapSeconds:   defaultCacheRetentionMaxGapSec,
		MinHitRate:      defaultCacheRetentionMinHitRate,
		MinValidSamples: defaultCacheRetentionMinValidCount,
	}
}

type parsedCacheRetentionQuery struct {
	projectID    int
	windowStart  time.Time
	windowEnd    time.Time
	channelIDs   []int
	channelTags  []string
	websiteHosts []string
	modelIDs     []string
	limit        int
	offset       int
}

func (s *ChannelCacheRetentionService) QueryStats(ctx context.Context, filter *ChannelModelCacheRetentionFilter) (*ChannelModelCacheRetentionResult, error) {
	if filter == nil {
		filter = &ChannelModelCacheRetentionFilter{}
	}

	projectID, err := authorizeChannelCacheRetention(ctx, filter.ProjectID)
	if err != nil {
		return nil, err
	}

	parsed, err := s.parseQuery(projectID, filter)
	if err != nil {
		return nil, err
	}

	rule := defaultChannelModelCacheRetentionRule()

	// All reads below run with host authority strictly inside the authorized
	// project boundary; cache keys always include projectID to prevent cross-project reuse.
	entry, err := authz.RunAsHost(ctx, s.client, "channel-model-cache-retention-stats", func(hostCtx context.Context) (*channelCacheRetentionCacheEntry, error) {
		cacheKey, err := parsed.cacheKey()
		if err != nil {
			return nil, err
		}

		if cached, err := s.cache.Get(hostCtx, cacheKey); err == nil && cached != nil {
			return cached, nil
		}

		return s.flight.do(hostCtx, cacheKey, func(sharedCtx context.Context) (*channelCacheRetentionCacheEntry, error) {
			if cached, err := s.cache.Get(sharedCtx, cacheKey); err == nil && cached != nil {
				return cached, nil
			}
			computed, err := s.compute(sharedCtx, parsed, rule)
			if err != nil {
				return nil, err
			}
			if setErr := s.cache.Set(sharedCtx, cacheKey, computed, store.WithExpiration(cacheRetentionCacheTTL)); setErr != nil {
				log.Warn(sharedCtx, "failed to cache channel model cache retention stats", log.Cause(setErr))
			}
			return computed, nil
		})
	})
	if err != nil {
		return nil, err
	}

	totalCount := len(entry.Items)
	startIdx := min(parsed.offset, totalCount)
	endIdx := min(startIdx+parsed.limit, totalCount)
	pageItems := make([]*ChannelModelCacheRetentionStat, 0, endIdx-startIdx)
	pageItems = append(pageItems, entry.Items[startIdx:endIdx]...)

	return &ChannelModelCacheRetentionResult{
		WindowStart:          entry.WindowStart,
		WindowEnd:            entry.WindowEnd,
		RawDataAvailableFrom: entry.RawDataAvailableFrom,
		PartialRawCoverage:   entry.PartialRawCoverage,
		TotalCount:           totalCount,
		HasMore:              endIdx < totalCount,
		Rule:                 rule,
		Items:                pageItems,
	}, nil
}

func parseRequestedProjectID(requestedProject *objects.GUID) (int, error) {
	if requestedProject == nil {
		return 0, nil
	}
	if requestedProject.Type != ent.TypeProject || requestedProject.ID <= 0 {
		return 0, xerrors.InvalidInputError("invalid projectID")
	}
	return requestedProject.ID, nil
}

func authorizeChannelCacheRetention(ctx context.Context, requestedProject *objects.GUID) (int, error) {
	p, ok := authz.GetPrincipal(ctx)
	if !ok {
		return 0, xerrors.ForbiddenError("permission denied")
	}

	switch p.Type {
	case authz.PrincipalTypeAPIKey:
		key, ok := contexts.GetAPIKey(ctx)
		if !ok || key == nil {
			return 0, xerrors.ForbiddenError("permission denied")
		}
		if key.Type != apikey.TypeServiceAccount {
			return 0, xerrors.ForbiddenError("only service account API keys may query channel model cache retention stats")
		}
		if !slices.Contains(key.Scopes, string(scopes.ScopeReadRequests)) || !slices.Contains(key.Scopes, string(scopes.ScopeReadChannels)) {
			return 0, xerrors.ForbiddenError("missing required scopes: read_requests and read_channels")
		}
		keyProjectID := key.ProjectID
		if keyProjectID <= 0 && key.Edges.Project != nil {
			keyProjectID = key.Edges.Project.ID
		}
		if keyProjectID <= 0 {
			return 0, xerrors.ForbiddenError("service account has no project scope")
		}
		if ctxProjectID, hasCtx := contexts.GetProjectID(ctx); hasCtx && ctxProjectID != keyProjectID {
			return 0, xerrors.ForbiddenError("project ID is not allowed for this API key")
		}
		requestedProjectID, err := parseRequestedProjectID(requestedProject)
		if err != nil {
			return 0, err
		}
		if requestedProjectID > 0 && requestedProjectID != keyProjectID {
			return 0, xerrors.ForbiddenError("projectID does not match service account project")
		}
		return keyProjectID, nil

	case authz.PrincipalTypeUser, authz.PrincipalTypePlugin:
		user, ok := contexts.GetUser(ctx)
		if !ok || user == nil {
			return 0, xerrors.ForbiddenError("permission denied")
		}
		if !scopes.EffectiveSystemScope(ctx, user, scopes.ScopeReadChannels) {
			return 0, xerrors.ForbiddenError("missing required scope: read_channels")
		}

		requestedProjectID, err := parseRequestedProjectID(requestedProject)
		if err != nil {
			return 0, err
		}

		ctxProjectID, hasCtxProj := contexts.GetProjectID(ctx)
		hasSystemReadRequests := scopes.EffectiveSystemScope(ctx, user, scopes.ScopeReadRequests)

		if requestedProjectID > 0 {
			if !hasSystemReadRequests && !scopes.EffectiveProjectScope(ctx, user, requestedProjectID, scopes.ScopeReadRequests) {
				return 0, xerrors.ForbiddenError("missing required scope: read_requests")
			}
			return requestedProjectID, nil
		}

		if hasCtxProj && ctxProjectID > 0 {
			if !hasSystemReadRequests && !scopes.EffectiveProjectScope(ctx, user, ctxProjectID, scopes.ScopeReadRequests) {
				return 0, xerrors.ForbiddenError("missing required scope: read_requests")
			}
			return ctxProjectID, nil
		}

		if hasSystemReadRequests {
			return 0, nil
		}
		return 0, xerrors.ForbiddenError("missing required scope: read_requests")

	case authz.PrincipalTypeSystem, authz.PrincipalTypeTest:
		requestedProjectID, err := parseRequestedProjectID(requestedProject)
		if err != nil {
			return 0, err
		}
		if requestedProjectID > 0 {
			return requestedProjectID, nil
		}
		if ctxProjectID, hasCtx := contexts.GetProjectID(ctx); hasCtx && ctxProjectID > 0 {
			return ctxProjectID, nil
		}
		return 0, nil

	default:
		return 0, xerrors.ForbiddenError("permission denied")
	}
}

func (s *ChannelCacheRetentionService) parseQuery(projectID int, filter *ChannelModelCacheRetentionFilter) (parsedCacheRetentionQuery, error) {
	var windowStart, windowEnd time.Time
	switch {
	case (filter.StartTime == nil) != (filter.EndTime == nil):
		return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("startTime and endTime must both be provided or both omitted")
	case filter.StartTime == nil:
		// Align omitted default windows to the minute so callers share the 60s result cache
		// and avoid immediate pagination drift when paging within the same minute.
		windowEnd = s.now().UTC().Truncate(time.Minute)
		windowStart = windowEnd.Add(-defaultCacheRetentionWindow)
	default:
		windowStart = filter.StartTime.UTC()
		windowEnd = filter.EndTime.UTC()
		if !windowStart.Before(windowEnd) {
			return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("startTime must be before endTime")
		}
		if windowEnd.Sub(windowStart) > maxCacheRetentionWindow {
			return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("time window exceeds maximum span of 30 days")
		}
	}

	var channelIDs []int
	if len(filter.ChannelIDs) > 0 {
		seen := make(map[int]struct{}, len(filter.ChannelIDs))
		for _, guid := range filter.ChannelIDs {
			if guid.Type != ent.TypeChannel || guid.ID <= 0 {
				return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("invalid channelID")
			}
			if _, ok := seen[guid.ID]; !ok {
				seen[guid.ID] = struct{}{}
				channelIDs = append(channelIDs, guid.ID)
			}
		}
		slices.Sort(channelIDs)
	}

	var channelTags []string
	if len(filter.ChannelTags) > 0 {
		seen := make(map[string]struct{}, len(filter.ChannelTags))
		for _, rawTag := range filter.ChannelTags {
			tag := strings.TrimSpace(rawTag)
			if tag == "" {
				return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("channelTags must not contain empty values")
			}
			if _, ok := seen[tag]; !ok {
				seen[tag] = struct{}{}
				channelTags = append(channelTags, tag)
			}
		}
		slices.Sort(channelTags)
	}

	var websiteHosts []string
	if len(filter.WebsiteHosts) > 0 {
		seen := make(map[string]struct{}, len(filter.WebsiteHosts))
		for _, rawHost := range filter.WebsiteHosts {
			host, err := normalizeFilterWebsiteHost(rawHost)
			if err != nil {
				return parsedCacheRetentionQuery{}, err
			}
			if _, ok := seen[host]; !ok {
				seen[host] = struct{}{}
				websiteHosts = append(websiteHosts, host)
			}
		}
		slices.Sort(websiteHosts)
	}

	var modelIDs []string
	if len(filter.ModelIDs) > 0 {
		seen := make(map[string]struct{}, len(filter.ModelIDs))
		for _, rawModel := range filter.ModelIDs {
			m := strings.TrimSpace(rawModel)
			if m == "" {
				return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("modelIDs must not contain empty values")
			}
			if _, ok := seen[m]; !ok {
				seen[m] = struct{}{}
				modelIDs = append(modelIDs, m)
			}
		}
		slices.Sort(modelIDs)
	}

	limit := defaultCacheRetentionLimit
	if filter.Limit != nil {
		if *filter.Limit <= 0 || *filter.Limit > maxCacheRetentionLimit {
			return parsedCacheRetentionQuery{}, xerrors.InvalidInputError(fmt.Sprintf("limit must be between 1 and %d", maxCacheRetentionLimit))
		}
		limit = *filter.Limit
	}

	offset := 0
	if filter.Offset != nil {
		if *filter.Offset < 0 {
			return parsedCacheRetentionQuery{}, xerrors.InvalidInputError("offset must be non-negative")
		}
		offset = *filter.Offset
	}

	return parsedCacheRetentionQuery{
		projectID:    projectID,
		windowStart:  windowStart,
		windowEnd:    windowEnd,
		channelIDs:   channelIDs,
		channelTags:  channelTags,
		websiteHosts: websiteHosts,
		modelIDs:     modelIDs,
		limit:        limit,
		offset:       offset,
	}, nil
}

func (q parsedCacheRetentionQuery) cacheKey() (string, error) {
	payload, err := json.Marshal(struct {
		ProjectID    int      `json:"project_id"`
		WindowStart  string   `json:"window_start"`
		WindowEnd    string   `json:"window_end"`
		ChannelIDs   []int    `json:"channel_ids,omitempty"`
		ChannelTags  []string `json:"channel_tags,omitempty"`
		WebsiteHosts []string `json:"website_hosts,omitempty"`
		ModelIDs     []string `json:"model_ids,omitempty"`
	}{
		ProjectID:    q.projectID,
		WindowStart:  q.windowStart.Format(time.RFC3339Nano),
		WindowEnd:    q.windowEnd.Format(time.RFC3339Nano),
		ChannelIDs:   q.channelIDs,
		ChannelTags:  q.channelTags,
		WebsiteHosts: q.websiteHosts,
		ModelIDs:     q.modelIDs,
	})
	if err != nil {
		return "", fmt.Errorf("marshal cache retention key: %w", err)
	}
	return fmt.Sprintf("channel-model-cache-retention:v1:proj:%d:%x", q.projectID, sha256.Sum256(payload)), nil
}

func extractNormalizedHTTPURLHost(raw string) (string, *url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", nil, false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", nil, false
	}
	return host, u, true
}

// normalizeWebsiteHost extracts the lowercase hostname strictly from channel.website_url.
// URLs carrying userinfo or non-http(s) schemes are rejected (returns nil); never falls back to base_url.
func normalizeWebsiteHost(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	host, _, ok := extractNormalizedHTTPURLHost(trimmed)
	if !ok {
		return nil
	}
	return &host
}

// normalizeFilterWebsiteHost accepts a lowercase/uppercase hostname (e.g. "api.example.com")
// or an http(s) URL without userinfo, rejecting bare host strings carrying ports, paths, or queries.
func normalizeFilterWebsiteHost(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", xerrors.InvalidInputError("invalid websiteHosts value")
	}
	hasScheme := strings.Contains(trimmed, "://")
	candidate := trimmed
	if !hasScheme {
		candidate = "https://" + candidate
	}
	host, u, ok := extractNormalizedHTTPURLHost(candidate)
	if !ok {
		return "", xerrors.InvalidInputError("invalid websiteHosts value")
	}
	if !hasScheme && (u.Port() != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "") {
		return "", xerrors.InvalidInputError("invalid websiteHosts value")
	}
	return host, nil
}

type channelModelKey struct {
	channelID int
	modelID   string
}

type fullUsageAggRow struct {
	ChannelID         int    `json:"channel_id"`
	ModelID           string `json:"model_id"`
	RequestCount      int    `json:"request_count"`
	TotalInputTokens  int64  `json:"total_input_tokens"`
	TotalCachedTokens int64  `json:"total_cached_tokens"`
}

type channelMetadataView struct {
	name        *string
	channelType *string
	status      *string
	deleted     bool
	tags        []string
	websiteHost *string
}

func (s *ChannelCacheRetentionService) compute(ctx context.Context, q parsedCacheRetentionQuery, rule *ChannelModelCacheRetentionRule) (*channelCacheRetentionCacheEntry, error) {
	rawAvailableFrom, partialRawCoverage, err := s.resolveRawDataCoverage(ctx, q.projectID, q.windowStart)
	if err != nil {
		return nil, err
	}

	// Phase A: Aggregate full-window usage directly from usage_logs by (channel_id, model_id).
	fullRows, err := s.queryFullUsageAgg(ctx, q)
	if err != nil {
		return nil, err
	}
	if len(fullRows) == 0 {
		return &channelCacheRetentionCacheEntry{
			WindowStart:          q.windowStart,
			WindowEnd:            q.windowEnd,
			RawDataAvailableFrom: rawAvailableFrom,
			PartialRawCoverage:   partialRawCoverage,
			Items:                []*ChannelModelCacheRetentionStat{},
		}, nil
	}

	fullByKey := make(map[channelModelKey]fullUsageAggRow, len(fullRows))
	channelIDSet := make(map[int]struct{}, len(fullRows))
	modelIDSet := make(map[string]struct{}, len(fullRows))
	for _, row := range fullRows {
		key := channelModelKey{channelID: row.ChannelID, modelID: row.ModelID}
		fullByKey[key] = row
		channelIDSet[row.ChannelID] = struct{}{}
		modelIDSet[row.ModelID] = struct{}{}
	}

	// Phase B: Build full per-model session sequences (across all channels) before applying
	// channel/website/tag filters so A -> B -> A turns never bridge across intermediate channel B.
	allowedModels := lo.Keys(modelIDSet)
	slices.Sort(allowedModels)
	bucketsByKey, snapshotNames, err := s.computeContinuationBuckets(ctx, q, rule, fullByKey, allowedModels)
	if err != nil {
		return nil, err
	}

	allChannelIDs := lo.Keys(channelIDSet)
	slices.Sort(allChannelIDs)
	channelMeta, err := s.loadChannelMetadata(ctx, q.projectID, allChannelIDs, snapshotNames)
	if err != nil {
		return nil, err
	}

	// Apply channelTags and websiteHosts filters (OR within each dimension, AND across dimensions).
	tagSet := sliceToSet(q.channelTags)
	hostSet := sliceToSet(q.websiteHosts)

	items := make([]*ChannelModelCacheRetentionStat, 0, len(fullByKey))
	for key, agg := range fullByKey {
		meta := channelMeta[key.channelID]
		if !matchesChannelFilters(meta, tagSet, hostSet) {
			continue
		}

		stat := &ChannelModelCacheRetentionStat{
			ChannelID:         objects.GUID{ID: key.channelID, Type: ent.TypeChannel},
			ChannelName:       meta.name,
			ChannelType:       meta.channelType,
			ChannelStatus:     meta.status,
			ChannelDeleted:    meta.deleted,
			ChannelTags:       meta.tags,
			WebsiteHost:       meta.websiteHost,
			ModelID:           key.modelID,
			RequestCount:      agg.RequestCount,
			TotalInputTokens:  agg.TotalInputTokens,
			TotalCachedTokens: agg.TotalCachedTokens,
		}
		if agg.TotalInputTokens > 0 {
			rate := float64(agg.TotalCachedTokens) / float64(agg.TotalInputTokens)
			stat.AvgCacheHitRate = &rate
		}

		if buckets, ok := bucketsByKey[key]; ok {
			applyBucketMetrics(stat, buckets, rule)
		}

		items = append(items, stat)
	}

	slices.SortFunc(items, func(a, b *ChannelModelCacheRetentionStat) int {
		if c := cmp.Compare(b.RequestCount, a.RequestCount); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ChannelID.ID, b.ChannelID.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.ModelID, b.ModelID)
	})

	return &channelCacheRetentionCacheEntry{
		WindowStart:          q.windowStart,
		WindowEnd:            q.windowEnd,
		RawDataAvailableFrom: rawAvailableFrom,
		PartialRawCoverage:   partialRawCoverage,
		Items:                items,
	}, nil
}
