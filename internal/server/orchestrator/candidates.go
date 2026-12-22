package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

// ChannelModelsCandidate represents a resolved channel and its matched model entries.
type ChannelModelsCandidate struct {
	Channel         *biz.Channel
	Priority        int
	Models          []biz.ChannelModelEntry
	APIFormat       string // selected endpoint API format for this candidate
	geminiCacheBase string
	// modelAPIFormats stores the selected endpoint format for each model entry.
	// Models are retried in order, so the candidate-level APIFormat is updated
	// from this slice whenever the current model changes.
	modelAPIFormats    []string
	tierPreference     tierPreference
	healthGate         *healthGateCandidateInfo
	SessionState       string // captured session selection, not prompt cache use
	TraceSticky        bool   // selected from the last successful trace or thread channel
	ModelRoutingPolicy *ModelRoutingPolicy
	ModelCard          *objects.ModelCard // resolved model's standard price and output limit

	continuationBound       bool   // prefer the original source and preserve this attempt's model
	continuationStrict      bool   // unresolved previous_response_id needs its original upstream
	continuationKeyRef      string // stable credential reference recovered from successful history
	continuationKeyHint     string // legacy, masked credential identity
	continuationUpstreamRef string // endpoint/account identity of the actual history
	// DefaultMaxTokens is the AxonHub model card output limit, used as the
	// Anthropic max_tokens fallback when the client omitted an output cap.
	// Zero means the catalog model has no usable limit.
	DefaultMaxTokens int64
}

// ModelRoutingPolicy contains model-level overrides carried from model
// resolution into the load-balancing decorator without another database query.
type ModelRoutingPolicy struct {
	LoadBalancerStrategy string
	TraceStickyMode      string
}

// resolvedAssociationCandidate keeps the association-level metadata produced by
// resolution so request-dependent filtering can run afterwards without mixing
// conditional logic into association matching.
type resolvedAssociationCandidate struct {
	channel  *biz.Channel
	priority int
	models   []biz.ChannelModelEntry
	when     *objects.ModelAssociationWhen
}

// CandidateSelector defines the interface for selecting channel model candidates.
type CandidateSelector interface {
	Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error)
}

// PreviousChannelProvider provides the most recently selected channel for
// trace and thread routing scopes.
type PreviousChannelProvider interface {
	GetPreviousChannelID(ctx context.Context, traceID int) (int, error)
	GetPreviousChannelIDByThread(ctx context.Context, threadID int) (int, error)
}

// associationCacheEntry stores cached association resolution results.
type associationCacheEntry struct {
	associations            []*objects.ModelAssociation
	associationSignature    string
	candidates              []*resolvedAssociationCandidate
	channelCount            int
	latestChannelUpdateTime time.Time
	latestModelUpdateTime   time.Time
	channelCacheVersion     int64
	cachedAt                time.Time
}

const (
	// associationCacheTTL is the time-to-live for association cache entries.
	// After this duration, cache entries are invalidated even if channels haven't changed.
	associationCacheTTL = 5 * time.Minute
)

// DefaultSelector routes enabled registered models through their effective associations.
type DefaultSelector struct {
	ChannelService *biz.ChannelService
	ModelService   *biz.ModelService
	SystemService  *biz.SystemService

	// Association resolution cache
	cacheMu          sync.RWMutex
	associationCache map[string]*associationCacheEntry
}

func NewDefaultSelector(channelService *biz.ChannelService, modelService *biz.ModelService, systemService *biz.SystemService) *DefaultSelector {
	return &DefaultSelector{
		ChannelService:   channelService,
		ModelService:     modelService,
		SystemService:    systemService,
		associationCache: make(map[string]*associationCacheEntry),
	}
}

func (s *DefaultSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.selectModelCandidates(ctx, req)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %q", biz.ErrInvalidModel, req.Model)
		}

		return nil, fmt.Errorf("%w: %q", err, req.Model)
	}

	return candidates, nil
}

func (s *DefaultSelector) selectModelCandidates(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	key, _ := contexts.GetAPIKey(ctx)
	scope := s.ModelService.ModelChannelScope(ctx, key)
	settings := s.modelSettings(ctx)
	for model, err := range s.ModelService.MatchingModels(ctx, req.Model) {
		if err != nil {
			return nil, fmt.Errorf("failed to query AxonHub Model: %w", err)
		}
		associations := biz.EffectiveModelAssociationsForRequest(settings, model, req.Model)
		resolved, err := s.modelAssociationsForRequest(ctx, model, settings, req.Model, associations)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve associations: %w", err)
		}
		if scope != nil {
			resolved = lo.Filter(resolved, func(candidate *resolvedAssociationCandidate, _ int) bool {
				return scope.Allows(candidate.channel.Channel)
			})
			if len(resolved) == 0 {
				excluded, err := scope.ExcludesAllTargets(associations)
				if err != nil {
					return nil, err
				}
				if excluded {
					continue
				}
			}
		}
		return candidatesForMatchedModel(ctx, req, model, resolved)
	}
	return nil, &ent.NotFoundError{}
}

func (s *DefaultSelector) modelAssociationsForRequest(ctx context.Context, model *ent.Model, systemSettings *biz.SystemModelSettings, requestModel string, associations []*objects.ModelAssociation) ([]*resolvedAssociationCandidate, error) {
	developerAssociationCount, modelAssociationCount, developerInheritanceDisabled := effectiveAssociationSourceCounts(systemSettings, model)
	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "computed effective model associations",
			log.String("model", model.ModelID),
			log.String("developer", model.Developer),
			log.Int("developer_association_count", developerAssociationCount),
			log.Int("model_association_count", modelAssociationCount),
			log.Bool("developer_inheritance_disabled", developerInheritanceDisabled),
			log.Int("effective_association_count", len(associations)),
		)
	}
	if len(associations) == 0 {
		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "model has no associations", log.String("model", requestModel))
		}

		return nil, nil
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "model associations found",
			log.String("model", requestModel),
			log.Int("association_count", len(associations)),
			log.Any("associations", associations),
		)
	}

	return s.resolveAssociationsForRequest(ctx, model, associations, requestModel)
}

func candidatesForMatchedModel(ctx context.Context, req *llm.Request, model *ent.Model, resolvedCandidates []*resolvedAssociationCandidate) ([]*ChannelModelsCandidate, error) {
	matched := matchAssociationConditions(ctx, req, resolvedCandidates)
	candidates := aggregateChannelModelCandidates(ctx, req, matched)
	if len(candidates) == 0 {
		if req.RequestType == llm.RequestTypeChat {
			for _, candidate := range matched {
				if candidate == nil {
					continue
				}
				for _, entry := range candidate.models {
					mapped := *req
					mapped.Model = entry.ActualModel
					feature := llm.ResponsesOnlyFeature(&mapped)
					if feature == "" && llm.HasAllowedTools(&mapped) {
						feature = "allowed_tools"
					}
					if feature != "" {
						return nil, &llm.ResponseError{StatusCode: http.StatusUnprocessableEntity, Detail: llm.ErrorDetail{
							Type: "invalid_request_error", Code: "no_compatible_endpoint",
							Message: fmt.Sprintf("No eligible endpoint for model %q supports %s.", req.Model, feature),
						}}
					}
				}
			}
		}
		// A scoped association matched this search, but none of its endpoints can serve it.
		if req.RequestType == llm.RequestTypeAlphaSearch && slices.ContainsFunc(matched, func(candidate *resolvedAssociationCandidate) bool {
			return candidate != nil && len(candidate.models) > 0
		}) {
			return nil, &llm.ResponseError{
				StatusCode: http.StatusUnprocessableEntity,
				Detail: llm.ErrorDetail{
					Type:    "invalid_request_error",
					Code:    "no_compatible_endpoint",
					Message: fmt.Sprintf("No eligible channel for model %q supports the Alpha Search endpoint (/v1/alpha/search).", req.Model),
				},
			}
		}

		if log.DebugEnabled(ctx) {
			log.Debug(ctx, "no candidates matched request conditions",
				log.String("model", req.Model),
			)
		}

		return candidates, nil
	}

	strategy := objects.RoutingPolicyDefault
	traceStickyMode := objects.RoutingPolicyDefault
	if model.Settings != nil {
		strategy = objects.NormalizeRoutingPolicyValue(model.Settings.LoadBalancerStrategy)
		traceStickyMode = objects.NormalizeRoutingPolicyValue(model.Settings.TraceStickyMode)
	}
	modelRoutingPolicy := &ModelRoutingPolicy{
		LoadBalancerStrategy: strategy,
		TraceStickyMode:      traceStickyMode,
	}
	defaultMaxTokens := modelCardOutputLimit(model)
	for _, candidate := range candidates {
		candidate.ModelRoutingPolicy = modelRoutingPolicy
		candidate.ModelCard = model.ModelCard
		candidate.DefaultMaxTokens = defaultMaxTokens
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "selected model candidates for model",
			log.String("model", req.Model),
			log.Int("count", len(candidates)),
			log.Any("candidates", candidates),
		)
	}

	return candidates, nil
}

// resolveAssociations resolves model associations into an intermediate form that
// still retains each association's `When` condition. The caller can then apply
// request-specific filtering in a dedicated pass after structural matching.
// Results are cached per model ID and invalidated when channel count, latest
// update time, or model update time changes.
func (s *DefaultSelector) resolveAssociations(
	ctx context.Context,
	model *ent.Model,
	associations []*objects.ModelAssociation,
) ([]*resolvedAssociationCandidate, error) {
	return s.resolveAssociationsForRequest(ctx, model, associations, "")
}

func (s *DefaultSelector) resolveAssociationsForRequest(ctx context.Context, model *ent.Model, associations []*objects.ModelAssociation, requestModelID string) ([]*resolvedAssociationCandidate, error) {
	// Dynamic targets belong to this request, never to the shared model cache.
	dynamic := lo.ContainsBy(associations, func(a *objects.ModelAssociation) bool { return a != nil && !a.Disabled && a.Type == "channel_request" })
	// Read version before channels to avoid storing an older channel snapshot with
	// a newer cache version if the enabled-channels cache swaps between the reads.
	// The inverse interleaving only causes a conservative cache miss.
	channelCacheVersion := s.ChannelService.GetCacheVersion()
	channels := s.ChannelService.GetEnabledChannels()
	if len(channels) == 0 {
		return []*resolvedAssociationCandidate{}, nil
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "resolving associations",
			log.String("model", model.ModelID),
			log.Int("enabled_channels", len(channels)),
			log.Any("channel_names", lo.Map(channels, func(ch *biz.Channel, _ int) string { return ch.Name })),
		)
	}

	// Use model ID as cache key
	modelID := fmt.Sprintf("%s:%s", model.MatchType, model.ModelID)
	associationSignature := modelAssociationSignature(associations)
	channelCount := len(channels)
	latestChannelUpdateTime := s.getLatestChannelUpdateTime(channels)
	latestModelUpdateTime := model.UpdatedAt

	// Try to get from cache
	s.cacheMu.RLock()

	if entry, ok := s.associationCache[modelID]; ok && !dynamic {
		// Check if cache is still valid:
		// 1. Channel cache version hasn't changed (most reliable: detects any cache swap)
		// 2. Channel count hasn't changed
		// 3. No channel has been updated
		// 4. Model hasn't been updated
		// 5. Cache hasn't expired (5 minutes)
		if entry.channelCacheVersion == channelCacheVersion &&
			entry.associationSignature == associationSignature &&
			entry.channelCount == channelCount &&
			entry.latestChannelUpdateTime.Equal(latestChannelUpdateTime) &&
			entry.latestModelUpdateTime.Equal(latestModelUpdateTime) &&
			time.Since(entry.cachedAt) < associationCacheTTL {
			s.cacheMu.RUnlock()

			if log.DebugEnabled(ctx) {
				log.Debug(ctx, "using cached association resolution",
					log.String("model_id", modelID),
					log.Int("candidates", len(entry.candidates)),
					log.Duration("age", time.Since(entry.cachedAt)))
			}

			return entry.candidates, nil
		}
	}

	s.cacheMu.RUnlock()

	// Cache miss or invalid, resolve associations first. Request-specific `When`
	// filtering is intentionally deferred to a separate pass afterwards.
	matches := biz.MatchAssociationsForModel(associations, channels, requestModelID)

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "association matching results",
			log.String("model", model.ModelID),
			log.Int("matched_associations", len(matches)),
			log.Any("connections", lo.FlatMap(matches, func(match *biz.AssociationMatch, _ int) []map[string]any {
				return lo.Map(match.Connections, func(conn *biz.ModelChannelConnection, _ int) map[string]any {
					return map[string]any{
						"channel_id":   conn.Channel.ID,
						"channel_name": conn.Channel.Name,
						"priority":     conn.Priority,
						"model_count":  len(conn.Models),
						"has_when":     match.Association != nil && match.Association.When != nil,
						"models": lo.Map(conn.Models, func(entry biz.ChannelModelEntry, _ int) map[string]any {
							return map[string]any{
								"request_model": entry.RequestModel,
								"actual_model":  entry.ActualModel,
							}
						}),
					}
				})
			})),
		)
	}

	// Build channel lookup map for O(1) access
	channelMap := make(map[int]*biz.Channel, len(channels))
	for _, ch := range channels {
		channelMap[ch.ID] = ch
	}

	resolvedCandidates := make([]*resolvedAssociationCandidate, 0, len(matches))
	for _, match := range matches {
		for _, conn := range match.Connections {
			bizCh, found := channelMap[conn.Channel.ID]
			if !found || bizCh == nil {
				continue
			}

			resolvedCandidates = append(resolvedCandidates, &resolvedAssociationCandidate{
				channel:  bizCh,
				priority: conn.Priority,
				models:   append([]biz.ChannelModelEntry(nil), conn.Models...),
				when:     match.Association.When,
			})
		}
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "resolved association candidates",
			log.String("model", modelID),
			log.Int("resolved_candidates", len(resolvedCandidates)),
			log.Any("resolved_candidates_detail", lo.Map(resolvedCandidates, func(candidate *resolvedAssociationCandidate, _ int) map[string]any {
				return map[string]any{
					"channel_id":   candidate.channel.ID,
					"channel_name": candidate.channel.Name,
					"priority":     candidate.priority,
					"model_count":  len(candidate.models),
					"has_when":     candidate.when != nil,
				}
			})),
		)
	}

	// Update cache
	if dynamic {
		return resolvedCandidates, nil
	}
	s.cacheMu.Lock()
	s.associationCache[modelID] = &associationCacheEntry{
		associations:            append([]*objects.ModelAssociation(nil), associations...),
		associationSignature:    associationSignature,
		candidates:              resolvedCandidates,
		channelCount:            channelCount,
		latestChannelUpdateTime: latestChannelUpdateTime,
		latestModelUpdateTime:   latestModelUpdateTime,
		channelCacheVersion:     channelCacheVersion,
		cachedAt:                time.Now(),
	}
	s.cacheMu.Unlock()

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "cached association resolution",
			log.String("cache_key", model.ModelID),
			log.Int("candidates", len(resolvedCandidates)))
	}

	return resolvedCandidates, nil
}

func modelAssociationSignature(associations []*objects.ModelAssociation) string {
	h := fnv.New64a()
	writeSignatureInt(h, len(associations))
	for _, assoc := range associations {
		writeAssociationSignature(h, assoc)
	}

	return strconv.FormatUint(h.Sum64(), 16)
}

func writeAssociationSignature(h hash.Hash64, assoc *objects.ModelAssociation) {
	if assoc == nil {
		writeSignatureString(h, "<nil>")
		return
	}

	writeSignatureString(h, assoc.Type)
	writeSignatureInt(h, assoc.Priority)
	writeSignatureBool(h, assoc.Disabled)
	writeSignatureBool(h, assoc.PreferLatestVersion)
	writeSignatureBool(h, assoc.UseActualModelPrice)
	writeAssociationWhenSignature(h, assoc.When)
	if assoc.ChannelRequest != nil {
		writeSignatureString(h, "channelRequest")
		writeSignatureInt(h, assoc.ChannelRequest.ChannelID)
	}
	if assoc.ChannelModel != nil {
		writeSignatureString(h, "channelModel")
		writeSignatureInt(h, assoc.ChannelModel.ChannelID)
		writeSignatureString(h, assoc.ChannelModel.ModelID)
	}
	if assoc.ChannelRegex != nil {
		writeSignatureString(h, "channelRegex")
		writeSignatureInt(h, assoc.ChannelRegex.ChannelID)
		writeSignatureString(h, assoc.ChannelRegex.Pattern)
	}
	if assoc.Regex != nil {
		writeSignatureString(h, "regex")
		writeSignatureString(h, assoc.Regex.Pattern)
		writeExcludeSignature(h, assoc.Regex.Exclude)
	}
	if assoc.ModelID != nil {
		writeSignatureString(h, "modelId")
		writeSignatureString(h, assoc.ModelID.ModelID)
		writeExcludeSignature(h, assoc.ModelID.Exclude)
	}
	if assoc.ChannelTagsModel != nil {
		writeSignatureString(h, "channelTagsModel")
		writeStringSliceSignature(h, assoc.ChannelTagsModel.ChannelTags)
		writeSignatureString(h, assoc.ChannelTagsModel.ModelID)
	}
	if assoc.ChannelTagsRegex != nil {
		writeSignatureString(h, "channelTagsRegex")
		writeStringSliceSignature(h, assoc.ChannelTagsRegex.ChannelTags)
		writeSignatureString(h, assoc.ChannelTagsRegex.Pattern)
	}
}

func writeAssociationWhenSignature(h hash.Hash64, when *objects.ModelAssociationWhen) {
	if when == nil {
		writeSignatureString(h, "when:nil")
		return
	}

	writeSignatureString(h, "when")
	writeSignatureBool(h, when.Enabled)
	writeConditionSignature(h, when.Condition)
}

func writeConditionSignature(h hash.Hash64, condition *objects.Condition) {
	if condition == nil {
		writeSignatureString(h, "condition:nil")
		return
	}

	writeSignatureString(h, string(condition.Type))
	writeSignatureString(h, condition.Logic)
	writeSignatureString(h, condition.Field)
	writeSignatureString(h, condition.Operator)
	writeSignatureString(h, fmt.Sprintf("%T:%v", condition.Value, condition.Value))
	writeSignatureInt(h, len(condition.Conditions))
	for i := range condition.Conditions {
		writeConditionSignature(h, &condition.Conditions[i])
	}
}

func writeExcludeSignature(h hash.Hash64, excludes []*objects.ExcludeAssociation) {
	writeSignatureInt(h, len(excludes))
	for _, exclude := range excludes {
		if exclude == nil {
			writeSignatureString(h, "<nil>")
			continue
		}

		writeSignatureString(h, exclude.ChannelNamePattern)
		writeSignatureIntSlice(h, exclude.ChannelIds)
		writeStringSliceSignature(h, exclude.ChannelTags)
	}
}

func writeStringSliceSignature(h hash.Hash64, values []string) {
	writeSignatureInt(h, len(values))
	for _, value := range values {
		writeSignatureString(h, value)
	}
}

func writeSignatureIntSlice(h hash.Hash64, values []int) {
	writeSignatureInt(h, len(values))
	for _, value := range values {
		writeSignatureInt(h, value)
	}
}

func writeSignatureString(h hash.Hash64, value string) {
	_, _ = io.WriteString(h, value)
	_, _ = h.Write([]byte{0})
}

func writeSignatureInt(h hash.Hash64, value int) {
	writeSignatureString(h, strconv.Itoa(value))
}

func writeSignatureBool(h hash.Hash64, value bool) {
	if value {
		writeSignatureString(h, "1")
		return
	}

	writeSignatureString(h, "0")
}

func effectiveAssociationSourceCounts(systemSettings *biz.SystemModelSettings, m *ent.Model) (developerCount int, modelCount int, developerInheritanceDisabled bool) {
	if m == nil {
		return 0, 0, false
	}

	if m.Settings != nil {
		modelCount = len(m.Settings.Associations)
		developerInheritanceDisabled = m.Settings.DisableDeveloperSettingsInheritance
	}

	if systemSettings == nil || m.Developer == "" {
		return developerCount, modelCount, developerInheritanceDisabled
	}

	return len(biz.DeveloperModelAssociations(systemSettings, m.Developer)), modelCount, developerInheritanceDisabled
}

func aggregateChannelModelCandidates(ctx context.Context, req *llm.Request, resolvedCandidates []*resolvedAssociationCandidate) []*ChannelModelsCandidate {
	type candidateKey struct {
		channelID int
		priority  int
	}

	type channelModelKey struct {
		channelID int
		tierModelKey
	}

	candidates := make([]*ChannelModelsCandidate, 0, len(resolvedCandidates))
	candidateIndexByKey := make(map[candidateKey]int, len(resolvedCandidates))
	seenChannelModels := make(map[channelModelKey]struct{}, len(resolvedCandidates))
	preserveTierAliases := acceleratedChatRequest(req)

	for _, resolved := range resolvedCandidates {
		if resolved == nil || resolved.channel == nil {
			continue
		}
		// Different aliases for the same actual model can force different
		// protocols. Filter before deduplication so an unusable alias cannot
		// consume the slot of a later usable one. Keep cached resolution intact.
		selected := populateAPIFormat(ctx, []*ChannelModelsCandidate{{Channel: resolved.channel, Models: resolved.models}}, req)
		if len(selected) == 0 {
			continue
		}

		key := candidateKey{channelID: resolved.channel.ID, priority: resolved.priority}

		modelsToAppend := make([]biz.ChannelModelEntry, 0, len(selected[0].Models))
		formatsToAppend := make([]string, 0, len(selected[0].Models))
		for modelIndex, entry := range selected[0].Models {
			modelKey := channelModelKey{channelID: resolved.channel.ID, tierModelKey: tierModelKey{model: entry.ActualModel}}
			if preserveTierAliases {
				modelKey.tierModelKey = selected[0].tierModelKey(modelIndex)
			}
			if _, exists := seenChannelModels[modelKey]; exists {
				continue
			}

			seenChannelModels[modelKey] = struct{}{}

			modelsToAppend = append(modelsToAppend, entry)
			formatsToAppend = append(formatsToAppend, selected[0].modelAPIFormats[modelIndex])
		}

		if len(modelsToAppend) == 0 {
			continue
		}

		idx, ok := candidateIndexByKey[key]
		if !ok {
			candidates = append(candidates, &ChannelModelsCandidate{
				Channel:  resolved.channel,
				Priority: resolved.priority,
				Models:   []biz.ChannelModelEntry{},
			})
			idx = len(candidates) - 1
			candidateIndexByKey[key] = idx
		}

		candidates[idx].Models = append(candidates[idx].Models, modelsToAppend...)
		candidates[idx].modelAPIFormats = append(candidates[idx].modelAPIFormats, formatsToAppend...)
		candidates[idx].APIFormat = candidates[idx].modelAPIFormats[0]
	}

	return candidates
}

func modelCardOutputLimit(m *ent.Model) int64 {
	if m == nil || m.ModelCard == nil || m.ModelCard.Limit.Output <= 0 {
		return 0
	}

	return int64(m.ModelCard.Limit.Output)
}

// getLatestChannelUpdateTime returns the latest update time among all channels.
func (s *DefaultSelector) getLatestChannelUpdateTime(channels []*biz.Channel) time.Time {
	if len(channels) == 0 {
		return time.Time{}
	}

	latest := channels[0].UpdatedAt
	for _, ch := range channels[1:] {
		if ch.UpdatedAt.After(latest) {
			latest = ch.UpdatedAt
		}
	}

	return latest
}

// SelectedChannelsSelector is a decorator that filters candidates by allowed channel IDs.
type SelectedChannelsSelector struct {
	wrapped           CandidateSelector
	allowedChannelIDs []int
}

// WithSelectedChannelsSelector creates a selector that filters by allowed channel IDs.
// If allowedChannelIDs is nil or empty, all candidates from the wrapped selector are returned.
func WithSelectedChannelsSelector(wrapped CandidateSelector, allowedChannelIDs []int) *SelectedChannelsSelector {
	return &SelectedChannelsSelector{
		wrapped:           wrapped,
		allowedChannelIDs: allowedChannelIDs,
	}
}

func (s *SelectedChannelsSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}

	// If no allowed IDs specified, return all candidates
	if len(s.allowedChannelIDs) == 0 {
		return candidates, nil
	}

	// Build allowed set for O(1) lookup
	allowedSet := lo.SliceToMap(s.allowedChannelIDs, func(id int) (int, struct{}) {
		return id, struct{}{}
	})

	// Filter candidates by allowed channel IDs
	filtered := lo.Filter(candidates, func(c *ChannelModelsCandidate, _ int) bool {
		_, ok := allowedSet[c.Channel.ID]
		return ok
	})

	return filtered, nil
}

// LoadBalancedSelector is a decorator that sorts candidates using load balancing strategies.
type RetryPolicyProvider interface {
	RetryPolicyOrDefault(context.Context) *biz.RetryPolicy
}

type LoadBalancedSelector struct {
	policy                  RetryPolicyProvider
	wrapped                 CandidateSelector
	loadBalancer            *LoadBalancer
	loadBalancers           map[string]*LoadBalancer
	retryPolicy             *biz.RetryPolicy
	previousChannelProvider PreviousChannelProvider
	apiKey                  *ent.APIKey
	effectiveRoutingPolicy  *EffectiveRoutingPolicy
	quotaGate               *QuotaRoutingGate
	preferNative            bool
}

// WithLoadBalancedSelector creates a selector that applies load balancing to sort candidates.
// The retry policy determines the trace sticky mode and how many candidates to keep.
func WithLoadBalancedSelector(wrapped CandidateSelector, loadBalancer *LoadBalancer, retryPolicy *biz.RetryPolicy) *LoadBalancedSelector {
	return &LoadBalancedSelector{
		wrapped:      wrapped,
		loadBalancer: loadBalancer,
		retryPolicy:  retryPolicy,
	}
}

// WithTraceStickyLoadBalancedSelector creates a load-balanced selector that
// can prioritize the last successful trace or thread channel before normal
// load balancing.
func WithTraceStickyLoadBalancedSelector(
	wrapped CandidateSelector,
	loadBalancer *LoadBalancer,
	retryPolicy *biz.RetryPolicy,
	previousChannelProvider PreviousChannelProvider,
) *LoadBalancedSelector {
	return &LoadBalancedSelector{
		wrapped:                 wrapped,
		loadBalancer:            loadBalancer,
		retryPolicy:             retryPolicy,
		previousChannelProvider: previousChannelProvider,
	}
}

// WithRoutingPolicyLoadBalancedSelector applies the effective request routing
// policy after the mapped model has been resolved.
func WithRoutingPolicyLoadBalancedSelector(
	wrapped CandidateSelector,
	loadBalancers map[string]*LoadBalancer,
	retryPolicy *biz.RetryPolicy,
	previousChannelProvider PreviousChannelProvider,
	apiKey *ent.APIKey,
	effectiveRoutingPolicy *EffectiveRoutingPolicy,
	quotaGate *QuotaRoutingGate,
) *LoadBalancedSelector {
	return &LoadBalancedSelector{
		wrapped:                 wrapped,
		loadBalancers:           loadBalancers,
		retryPolicy:             retryPolicy,
		previousChannelProvider: previousChannelProvider,
		apiKey:                  apiKey,
		effectiveRoutingPolicy:  effectiveRoutingPolicy,
		quotaGate:               quotaGate,
	}
}

func (s *LoadBalancedSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}

	retryPolicy := s.retryPolicy
	if settings := requestSettingsFromContext(ctx); settings != nil {
		retryPolicy = &settings.RetryPolicy
	} else if s.policy != nil {
		retryPolicy = s.policy.RetryPolicyOrDefault(ctx)
	}
	loadBalancer := s.loadBalancer
	traceStickyMode := retryPolicy.TraceStickyMode
	if s.effectiveRoutingPolicy != nil {
		var modelRoutingPolicy *ModelRoutingPolicy
		if len(candidates) > 0 && candidates[0] != nil {
			modelRoutingPolicy = candidates[0].ModelRoutingPolicy
		}

		resolvedPolicy := deriveRoutingPolicy(retryPolicy, s.apiKey, modelRoutingPolicy)
		var appliedStrategy string
		loadBalancer, appliedStrategy = resolveLoadBalancer(s.loadBalancers, resolvedPolicy.LoadBalancerStrategy)
		if appliedStrategy != resolvedPolicy.LoadBalancerStrategy {
			log.Warn(ctx, "configured load balancer strategy is unavailable, falling back",
				log.String("requested_strategy", resolvedPolicy.LoadBalancerStrategy),
				log.String("applied_strategy", appliedStrategy),
			)
			resolvedPolicy.LoadBalancerStrategy = appliedStrategy
		}
		*s.effectiveRoutingPolicy = resolvedPolicy
		traceStickyMode = resolvedPolicy.TraceStickyMode
	}
	// Resolve the legal history source before applying tier eligibility. An
	// unrelated exact channel cannot continue an origin-bound response ID.
	tierRouting := usesTierRouting(req, candidates)
	var selected []*ChannelModelsCandidate
	var handled bool
	if tierRouting {
		selected, handled, err = selectResponsesContinuation(ctx, req, candidates, s.previousChannelProvider)
		if err != nil {
			return nil, err
		}
		if selected != nil {
			candidates = selected
		}
		candidates, err = rankResponsesTiers(ctx, req, candidates)
		if err != nil {
			return nil, err
		}
	}
	if s.quotaGate != nil {
		stickyID := 0
		if traceStickyMode == biz.TraceStickyPreferPreviousChannel {
			if selected, _, _ := s.selectTraceStickyCandidate(ctx, candidates); preferredTierAmong(selected, candidates) {
				stickyID = selected.Channel.ID
			}
		}
		candidates = s.quotaGate.Filter(ctx, candidates, req, stickyID)
	}
	if tierRouting {
		selected = selectBoundTierAssociation(candidates)
	} else {
		selected, handled, err = selectResponsesContinuation(ctx, req, candidates, s.previousChannelProvider)
	}
	if handled || err != nil {
		if err != nil || loadBalancer == nil {
			return selected, err
		}
		if loadBalancer.healthGate != nil {
			return s.selectHealthGated(ctx, req, selected, retryPolicy, traceStickyMode, loadBalancer)
		}
		requiredCount := 1
		if retryPolicy.Enabled {
			requiredCount += retryPolicy.MaxChannelRetries
		}
		if len(selected) > 0 && selected[0].continuationBound && preferredTierAmong(selected[0], selected) {
			fallbacks := s.sortCandidates(ctx, loadBalancer, selected[1:], req, max(requiredCount-1, 0), requiredCount, false)
			loadBalancer.TrackSelection(selected[0])
			return append(selected[:1:1], fallbacks...), nil
		}
		return s.sortCandidates(ctx, loadBalancer, selected, req, requiredCount, requiredCount, true), nil
	}
	if selected != nil {
		// Complete opaque history still needs a compatible protocol when its
		// preference expires; then resume ordinary session and priority routing.
		candidates = selected
	}
	if loadBalancer != nil && loadBalancer.healthGate != nil {
		return s.selectHealthGated(ctx, req, candidates, retryPolicy, traceStickyMode, loadBalancer)
	}

	requiredCount := 1
	if retryPolicy.Enabled {
		requiredCount = 1 + retryPolicy.MaxChannelRetries
	}

	markCandidateSessionState(candidates, "disabled")
	if traceStickyMode == biz.TraceStickyPreferPreviousChannel {
		stickyCandidate, remainingCandidates, sessionState := s.selectTraceStickyCandidate(ctx, candidates)
		markCandidateSessionState(candidates, sessionState)
		if preferredTierAmong(stickyCandidate, candidates) {
			stickyCandidate.TraceSticky = true

			fallbackCount := max(requiredCount-1, 0)
			fallbackCandidates := s.sortCandidates(ctx, loadBalancer, remainingCandidates, req, fallbackCount, requiredCount, false)
			result := append([]*ChannelModelsCandidate{stickyCandidate}, fallbackCandidates...)

			if loadBalancer != nil {
				loadBalancer.TrackSelection(stickyCandidate)
			}

			return result, nil
		}
	}

	return s.sortCandidates(ctx, loadBalancer, candidates, req, requiredCount, requiredCount, true), nil
}

func resolveLoadBalancer(loadBalancers map[string]*LoadBalancer, strategy string) (*LoadBalancer, string) {
	if loadBalancer := loadBalancers[strategy]; loadBalancer != nil {
		return loadBalancer, strategy
	}

	if loadBalancer := loadBalancers[biz.LoadBalancerStrategyAdaptive]; loadBalancer != nil {
		return loadBalancer, biz.LoadBalancerStrategyAdaptive
	}

	return nil, strategy
}

// selectTraceStickyCandidate selects the previous trace channel first, then
// the previous thread channel. A sticky channel must already be a
// valid candidate after every request-level filter has run.
func (s *LoadBalancedSelector) selectTraceStickyCandidate(ctx context.Context, candidates []*ChannelModelsCandidate) (*ChannelModelsCandidate, []*ChannelModelsCandidate, string) {
	if s.previousChannelProvider == nil || len(candidates) == 0 {
		return nil, candidates, "unrecorded"
	}
	state := "new"
	threadID, traceID := contexts.RoutingSessionIDs(ctx)
	if threadID == 0 && traceID == 0 {
		if turn := geminiTurnFrom(ctx); turn != nil && turn.previousChannel != 0 {
			if selected, remaining := extractStickyCandidate(candidates, turn.previousChannel); selected != nil {
				return selected, remaining, "reused"
			}
			return nil, candidates, "switched"
		}
	}
	if traceID != 0 {
		id, err := s.previousChannelProvider.GetPreviousChannelID(ctx, traceID)
		if err != nil {
			log.Warn(ctx, "failed to get previous trace channel", log.Int("trace_id", traceID), log.Cause(err))
			state = "unrecorded"
		} else if id != 0 {
			state = "switched"
			if selected, remaining := extractStickyCandidate(candidates, id); selected != nil {
				return selected, remaining, "reused"
			}
		}
	}
	if threadID == 0 {
		return nil, candidates, state
	}
	id, err := s.previousChannelProvider.GetPreviousChannelIDByThread(ctx, threadID)
	if err != nil {
		log.Warn(ctx, "failed to get previous thread channel", log.Int("thread_id", threadID), log.Cause(err))
		return nil, candidates, "unrecorded"
	}
	if id != 0 {
		state = "switched"
		if selected, remaining := extractStickyCandidate(candidates, id); selected != nil {
			return selected, remaining, "reused"
		}
	}
	return nil, candidates, state
}

// extractStickyCandidate returns the highest-priority candidate for channelID
// and removes every candidate for that channel from the fallback set. This
// prevents a sticky channel from receiving another retry budget through a
// duplicate association entry after its same-channel retries are exhausted.
func extractStickyCandidate(
	candidates []*ChannelModelsCandidate,
	channelID int,
) (*ChannelModelsCandidate, []*ChannelModelsCandidate) {
	if channelID == 0 {
		return nil, candidates
	}

	var stickyCandidate *ChannelModelsCandidate
	remainingCandidates := make([]*ChannelModelsCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil || candidate.Channel == nil || candidate.Channel.ID != channelID || !candidate.Channel.SessionReuseEnabled() {
			remainingCandidates = append(remainingCandidates, candidate)
			continue
		}

		if stickyCandidate == nil || candidate.tierPreference < stickyCandidate.tierPreference ||
			(candidate.tierPreference == stickyCandidate.tierPreference && candidate.Priority < stickyCandidate.Priority) {
			stickyCandidate = candidate
		}
	}

	if stickyCandidate == nil {
		return nil, candidates
	}

	stickyClone := *stickyCandidate

	return &stickyClone, remainingCandidates
}

func (s *LoadBalancedSelector) sortCandidates(
	ctx context.Context,
	loadBalancer *LoadBalancer,
	candidates []*ChannelModelsCandidate,
	req *llm.Request,
	requiredCount int,
	// sortTopK stays the retry-policy size even when fewer candidates are
	// required: the partial sort orders tied scores differently for each k.
	sortTopK int,
	trackSelection bool,
) []*ChannelModelsCandidate {
	if requiredCount <= 0 {
		return nil
	}

	if len(candidates) <= 1 {
		if trackSelection && loadBalancer != nil && len(candidates) == 1 {
			loadBalancer.TrackSelection(candidates[0])
		}
		return candidates
	}

	// Group candidates by priority first (lower priority value = higher priority)
	type groupKey struct {
		tier         tierPreference
		priority     int
		protocolRank int
	}
	priorityGroups := make(map[groupKey][]*ChannelModelsCandidate)
	for _, c := range candidates {
		key := groupKey{tier: c.tierPreference, priority: c.Priority}
		if s.preferNative && c.APIFormat != string(req.APIFormat) {
			key.protocolRank = 2
			if other := compatibleResponsesAPIFormat(req.APIFormat); other != "" && c.APIFormat == other {
				key.protocolRank = 1
			}
		}
		priorityGroups[key] = append(priorityGroups[key], c)
	}

	// Get sorted priority keys (lower priority value = higher priority)
	priorities := lo.Keys(priorityGroups)

	// Sort priorities: lower value = higher priority
	slices.SortFunc(priorities, func(a, b groupKey) int {
		if a.tier != b.tier {
			return cmp.Compare(a.tier, b.tier)
		}
		if a.priority != b.priority {
			return cmp.Compare(a.priority, b.priority)
		}
		return cmp.Compare(a.protocolRank, b.protocolRank)
	})

	// For each priority group, apply load balancing to sort candidates within the group
	// Stop early if we have collected enough candidates
	var result []*ChannelModelsCandidate

	for _, p := range priorities {
		group := priorityGroups[p]

		// Apply load balancing to sort candidates within this priority group.
		useStream := req.Stream != nil && *req.Stream
		var sortedCandidates []*ChannelModelsCandidate
		if loadBalancer == nil {
			sortedCandidates = group
		} else {
			state, _ := ctx.Value(firstContentStateKey{}).(*PersistenceState)
			if state != nil && len(result) == 0 && trackSelection {
				state.routeSort = newFirstContentSort(ctx, state, req, group)
			}
			sortedCandidates = loadBalancer.SortWithoutTracking(ctx, group, req.Model, useStream, sortTopK)
			if state != nil {
				state.routeSort = nil
			}
		}

		// Add candidates, but stop if we have enough
		remaining := requiredCount - len(result)
		if remaining <= 0 {
			break
		}

		if len(sortedCandidates) <= remaining {
			result = append(result, sortedCandidates...)
		} else {
			result = append(result, sortedCandidates[:remaining]...)
			break
		}
	}

	// Priority groups are sorted independently, but only the first candidate in
	// the final result is selected for the initial attempt. Track it once after
	// assembling the result so fallback groups are not counted prematurely.
	if trackSelection && loadBalancer != nil && len(result) > 0 {
		loadBalancer.TrackSelection(result[0])
	}

	if log.DebugEnabled(ctx) {
		log.Debug(ctx, "Load balanced candidates for model",
			log.String("model", req.Model),
			log.Int("total_candidates", len(candidates)),
			log.Int("sorted_candidates", len(result)),
			log.Int("required_count", requiredCount))
	}

	return result
}

// TagsFilterSelector is a decorator that filters candidates by allowed channel tags.
type TagsFilterSelector struct {
	wrapped   CandidateSelector
	tags      []string
	matchMode objects.ChannelTagsMatchMode
}

// WithChannelTagsFilterSelector creates a selector that filters by tags and match mode.
// If tags is empty, all candidates from the wrapped selector are returned.
func WithChannelTagsFilterSelector(wrapped CandidateSelector, tags []string, matchMode objects.ChannelTagsMatchMode) *TagsFilterSelector {
	return &TagsFilterSelector{
		wrapped:   wrapped,
		tags:      tags,
		matchMode: matchMode,
	}
}

func (s *TagsFilterSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.wrapped.Select(ctx, req)
	if err != nil {
		return nil, err
	}

	if len(s.tags) == 0 {
		return candidates, nil
	}

	candidates = lo.Filter(candidates, func(c *ChannelModelsCandidate, _ int) bool {
		return matchChannelTagsFilter(s.tags, s.matchMode, c.Channel.Tags)
	})

	return candidates, nil
}

func matchChannelTagsFilter(allowedTags []string, matchMode objects.ChannelTagsMatchMode, channelTags []string) bool {
	return objects.MatchChannelTags(allowedTags, matchMode, channelTags)
}

// SpecifiedChannelSelector allows selecting specific channels (including disabled ones) for testing.
type SpecifiedChannelSelector struct {
	ChannelService *biz.ChannelService
	ChannelID      objects.GUID
	// SelectedAPIKey, if non-empty, forces the outbound to use this specific API key.
	// Used by the channel key test flow to test a single key.
	SelectedAPIKey string
}

func NewSpecifiedChannelSelector(channelService *biz.ChannelService, channelID objects.GUID) *SpecifiedChannelSelector {
	return &SpecifiedChannelSelector{
		ChannelService: channelService,
		ChannelID:      channelID,
	}
}

func (s *SpecifiedChannelSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	var channel *biz.Channel
	var err error
	if probe := currentWSProbe(ctx); probe != nil && probe.channel.ID == s.ChannelID.ID {
		channel = probe.channel
	} else if s.SelectedAPIKey != "" {
		channel, err = s.ChannelService.GetChannelWithKey(ctx, s.ChannelID.ID, s.SelectedAPIKey)
	} else {
		channel, err = s.ChannelService.GetChannel(ctx, s.ChannelID.ID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get channel for test: %w", err)
	}

	entries := channel.GetModelEntries()

	entry, ok := entries[req.Model]
	if !ok {
		entry, ok = channel.GetDirectModelEntries()[req.Model]
	}
	if !ok {
		return nil, fmt.Errorf("model %s not supported in channel %s", req.Model, channel.Name)
	}

	apiFormat, _ := selectChannelAPIFormat(ctx, channel, []biz.ChannelModelEntry{entry}, req, req.Model)
	if probe := currentWSProbe(ctx); probe != nil && apiFormat != string(llm.APIFormatOpenAIResponse) && apiFormat != string(llm.APIFormatOpenAIResponseWebSocket) {
		probe.record(biz.ChannelWebSocketEvidence{State: "unknown", Stage: "preparation", Reason: "no_endpoint", Source: "probe", Model: entry.ActualModel})
		return nil, errNoWSEndpoint
	}
	if apiFormat == "" && (llm.HasConversionRequirements(req) || requiresChannelProtocolSelection(channel, req)) {
		return nil, fmt.Errorf("channel %s has no endpoint that can preserve the requested tools or response controls", channel.Name)
	}
	if requiresExplicitEndpoint(req.RequestType) && apiFormat == "" {
		return []*ChannelModelsCandidate{}, nil
	}

	candidate := &ChannelModelsCandidate{
		Channel:   channel,
		Priority:  0,
		Models:    []biz.ChannelModelEntry{entry},
		APIFormat: apiFormat,
	}

	return []*ChannelModelsCandidate{candidate}, nil
}

func (s *DefaultSelector) modelSettings(ctx context.Context) *biz.SystemModelSettings {
	if settings := requestSettingsFromContext(ctx); settings != nil {
		return &settings.ModelSettings
	}
	return s.SystemService.ModelSettingsOrDefault(ctx)
}
