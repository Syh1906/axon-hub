package biz

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
)

type retentionSampleBuckets struct {
	validSampleCount        int
	activeHitCount          int
	partialHitCount         int
	invalidationSampleCount int
	unknownMissCount        int
	validHitGaps            []float64
	invalidationGaps        []float64
}

type sessionPartitionKey struct {
	projectID       int
	source          string
	callerPrincipal string
	sessionKey      string
	executedModelID string
}

type sessionTurn struct {
	req              *ent.Request
	exec             *ent.RequestExecution
	usage            *ent.UsageLog
	comparableWinner bool
	executedModelID  string
	partition        sessionPartitionKey
}

func (t *sessionTurn) startedAt() time.Time {
	if !t.exec.CreatedAt.IsZero() {
		return t.exec.CreatedAt
	}
	return t.req.CreatedAt
}

// completedAt computes the upstream completion timestamp of the turn.
// Falls back to the start timestamp as an observed proxy when latency is absent.
func (t *sessionTurn) completedAt() time.Time {
	if t.exec.MetricsLatencyMs != nil && *t.exec.MetricsLatencyMs > 0 {
		base := t.exec.CreatedAt
		if base.IsZero() {
			base = t.req.CreatedAt
		}
		return base.Add(time.Duration(*t.exec.MetricsLatencyMs) * time.Millisecond)
	}
	if t.req.MetricsLatencyMs != nil && *t.req.MetricsLatencyMs > 0 {
		return t.req.CreatedAt.Add(time.Duration(*t.req.MetricsLatencyMs) * time.Millisecond)
	}
	return t.startedAt()
}

func (s *ChannelCacheRetentionService) computeContinuationBuckets(
	ctx context.Context,
	q parsedCacheRetentionQuery,
	rule *ChannelModelCacheRetentionRule,
	fullByKey map[channelModelKey]fullUsageAggRow,
	allowedModels []string,
) (map[channelModelKey]*retentionSampleBuckets, map[int]string, error) {
	inWindowReqs, err := s.queryInWindowSessionRequests(ctx, q.projectID, q.windowStart, q.windowEnd, allowedModels)
	if err != nil {
		return nil, nil, err
	}
	if len(inWindowReqs) == 0 {
		return nil, nil, nil
	}

	traceThreadMap, err := s.loadTraceThreads(ctx, q.projectID, collectTraceIDs(inWindowReqs))
	if err != nil {
		return nil, nil, err
	}

	inWindowReqIDs := make([]int, len(inWindowReqs))
	for i, r := range inWindowReqs {
		inWindowReqIDs[i] = r.ID
	}
	execsByReq, err := s.loadExecutionsByRequest(ctx, q.projectID, inWindowReqIDs)
	if err != nil {
		return nil, nil, err
	}

	// Track each active session's predecessor lookup cutoff on the adopted execution
	// CreatedAt axis (matching ROW_NUMBER and in-memory turn ordering): default is
	// windowStart, moved earlier to min(adopted.CreatedAt) when a session has a turn
	// whose execution started before windowStart and persisted its usage inside the window.
	clientSessionCutoffs := make(map[string]time.Time)
	threadCutoffs := make(map[int]time.Time)
	standaloneTraceCutoffs := make(map[int]time.Time)
	for _, r := range inWindowReqs {
		if _, ok := callerPrincipalKey(r); !ok {
			continue
		}
		adopted, _ := resolveTurnExecution(r, execsByReq[r.ID])
		if adopted == nil {
			continue
		}
		kind, strVal, intVal, ok := resolveSessionParts(r, traceThreadMap)
		if !ok {
			continue
		}
		cutoff := q.windowStart
		if adopted.CreatedAt.Before(q.windowStart) {
			cutoff = adopted.CreatedAt
		}
		switch kind {
		case sessionKindClient:
			if cur, exists := clientSessionCutoffs[strVal]; !exists || cutoff.Before(cur) {
				clientSessionCutoffs[strVal] = cutoff
			}
		case sessionKindThread:
			if cur, exists := threadCutoffs[intVal]; !exists || cutoff.Before(cur) {
				threadCutoffs[intVal] = cutoff
			}
		case sessionKindTrace:
			if cur, exists := standaloneTraceCutoffs[intVal]; !exists || cutoff.Before(cur) {
				standaloneTraceCutoffs[intVal] = cutoff
			}
		}
	}

	priorReqs, priorTraces, err := s.queryCrossWindowPredecessors(
		ctx,
		q.projectID,
		q.windowStart,
		allowedModels,
		clientSessionCutoffs,
		threadCutoffs,
		standaloneTraceCutoffs,
	)
	if err != nil {
		return nil, nil, err
	}
	maps.Copy(traceThreadMap, priorTraces)

	allReqs := make([]*ent.Request, 0, len(inWindowReqs)+len(priorReqs))
	seenReqID := make(map[int]struct{}, len(inWindowReqs)+len(priorReqs))
	for _, r := range inWindowReqs {
		if _, exists := seenReqID[r.ID]; exists {
			continue
		}
		seenReqID[r.ID] = struct{}{}
		allReqs = append(allReqs, r)
	}
	newPriorReqIDs := make([]int, 0, len(priorReqs))
	for _, r := range priorReqs {
		if _, exists := seenReqID[r.ID]; exists {
			continue
		}
		seenReqID[r.ID] = struct{}{}
		allReqs = append(allReqs, r)
		newPriorReqIDs = append(newPriorReqIDs, r.ID)
	}

	if len(newPriorReqIDs) > 0 {
		priorExecsByReq, err := s.loadExecutionsByRequest(ctx, q.projectID, newPriorReqIDs)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(execsByReq, priorExecsByReq)
	}

	reqIDs := make([]int, len(allReqs))
	for i, r := range allReqs {
		reqIDs[i] = r.ID
	}
	usagesByReq, err := s.loadUsageLogsByRequest(ctx, q.projectID, reqIDs)
	if err != nil {
		return nil, nil, err
	}

	allowedModelSet := sliceToSet(allowedModels)
	snapshotNames := make(map[int]string)
	partitions := make(map[sessionPartitionKey][]*sessionTurn)
	for _, r := range allReqs {
		caller, ok := callerPrincipalKey(r)
		if !ok {
			continue
		}
		sessionKey, ok := resolveSessionKey(r, traceThreadMap)
		if !ok {
			continue
		}
		reqExecs := execsByReq[r.ID]
		adopted, comparableWinner := resolveTurnExecution(r, reqExecs)
		if adopted == nil {
			continue
		}
		modelID := strings.TrimSpace(adopted.ModelID)
		if modelID == "" {
			continue
		}
		if len(allowedModelSet) > 0 {
			if _, ok := allowedModelSet[modelID]; !ok {
				continue
			}
		}
		if adopted.Selection != nil && adopted.Selection.ChannelName != "" {
			if _, exists := snapshotNames[adopted.ChannelID]; !exists {
				snapshotNames[adopted.ChannelID] = adopted.Selection.ChannelName
			}
		}
		var matchedUsage *ent.UsageLog
		if comparableWinner {
			matchedUsage = matchUniqueExecutionUsage(adopted, reqExecs, usagesByReq[r.ID])
		}
		pk := sessionPartitionKey{
			projectID:       r.ProjectID,
			source:          string(r.Source),
			callerPrincipal: caller,
			sessionKey:      sessionKey,
			executedModelID: modelID,
		}
		partitions[pk] = append(partitions[pk], &sessionTurn{
			req:              r,
			exec:             adopted,
			usage:            matchedUsage,
			comparableWinner: comparableWinner,
			executedModelID:  modelID,
			partition:        pk,
		})
	}

	bucketsByKey := make(map[channelModelKey]*retentionSampleBuckets)
	for _, turns := range partitions {
		// Sort by upstream execution start time so sequence order and idle gap
		// share the same timeline even when gateway queueing reorders attempts.
		slices.SortFunc(turns, func(a, b *sessionTurn) int {
			if c := a.startedAt().Compare(b.startedAt()); c != 0 {
				return c
			}
			if c := cmp.Compare(a.exec.ID, b.exec.ID); c != 0 {
				return c
			}
			return cmp.Compare(a.req.ID, b.req.ID)
		})

		for i := 1; i < len(turns); i++ {
			prev := turns[i-1]
			curr := turns[i]

			// Both adjacent turns must be uniquely attributable completed executions
			// with valid usage counts on the same channel.
			if !prev.comparableWinner || !curr.comparableWinner {
				continue
			}
			if !isValidUsageTokens(prev.usage) || !isValidUsageTokens(curr.usage) {
				continue
			}
			if curr.exec.ChannelID <= 0 || curr.exec.ChannelID != prev.exec.ChannelID {
				continue
			}

			// Anchor window membership to usage_logs.created_at (same as Phase A) so every
			// completed turn belongs to exactly one adjacent window.
			if curr.usage.CreatedAt.Before(q.windowStart) || !curr.usage.CreatedAt.Before(q.windowEnd) {
				continue
			}

			// Only attribute continuation samples to groups present in the window's usage summary.
			groupKey := channelModelKey{channelID: curr.exec.ChannelID, modelID: curr.executedModelID}
			if _, ok := fullByKey[groupKey]; !ok {
				continue
			}

			// Minimum scale & non-shrinking prompt context checks.
			if prev.usage.PromptTokens < int64(rule.MinPromptTokens) || curr.usage.PromptTokens < int64(rule.MinPromptTokens) {
				continue
			}
			if curr.usage.PromptTokens < prev.usage.PromptTokens {
				continue
			}

			// Real idle gap from prev completion to curr start.
			gapSeconds := curr.startedAt().Sub(prev.completedAt()).Seconds()
			if gapSeconds <= 0 || gapSeconds > float64(rule.MaxGapSeconds) {
				continue
			}

			// 3-state upstream identity check: known different identity is excluded from all 5 buckets.
			idState := compareUpstreamIdentity(prev.exec, curr.exec)
			if idState == upstreamIdentityDifferent {
				continue
			}

			b := bucketsByKey[groupKey]
			if b == nil {
				b = &retentionSampleBuckets{}
				bucketsByKey[groupKey] = b
			}

			if curr.usage.PromptCachedTokens > 0 {
				hitRate := float64(curr.usage.PromptCachedTokens) / float64(curr.usage.PromptTokens)
				if hitRate >= rule.MinHitRate {
					if gapSeconds >= float64(rule.MinIdleSeconds) {
						b.validSampleCount++
						b.validHitGaps = append(b.validHitGaps, gapSeconds)
					} else {
						b.activeHitCount++
					}
				} else {
					b.partialHitCount++
				}
			} else {
				if idState == upstreamIdentitySame && isCacheReadConfirmedZero(curr.usage) {
					b.invalidationSampleCount++
					b.invalidationGaps = append(b.invalidationGaps, gapSeconds)
				} else {
					b.unknownMissCount++
				}
			}
		}
	}

	return bucketsByKey, snapshotNames, nil
}

// resolveTurnExecution resolves both the execution that anchors r in the session sequence
// and whether it is a uniquely attributable completed winner eligible for sample pairing.
// Legacy requests without ResultExecutionID first check for a unique non-abandoned completed
// winner so a trailing failed or hedge_lost attempt cannot shadow it; otherwise they keep the
// latest upstream-active execution as a non-sample sequence blocker.
func resolveTurnExecution(r *ent.Request, execs []*ent.RequestExecution) (*ent.RequestExecution, bool) {
	if len(execs) == 0 {
		return nil, false
	}
	if r.ResultExecutionID != nil {
		for _, e := range execs {
			if e.ID == *r.ResultExecutionID && e.ProjectID == r.ProjectID && isExecutionUpstreamActive(r, e) {
				return e, e.Status == requestexecution.StatusCompleted
			}
		}
		return nil, false
	}

	deliveryFailure := r.Failure != nil && r.Failure.Stage == "delivery"
	var uniqueWinner *ent.RequestExecution
	winnerCount := 0
	var latestChannelActive *ent.RequestExecution
	var latestAnyActive *ent.RequestExecution

	for _, e := range execs {
		if e.ProjectID != r.ProjectID || !isExecutionUpstreamActive(r, e) {
			continue
		}
		if latestAnyActive == nil || e.ID > latestAnyActive.ID {
			latestAnyActive = e
		}
		channelMatches := r.ChannelID <= 0 || e.ChannelID == r.ChannelID
		if channelMatches && (latestChannelActive == nil || e.ID > latestChannelActive.ID) {
			latestChannelActive = e
		}
		if !channelMatches || isAbandonedRetryDecision(e.RetryDecision) {
			continue
		}
		if e.Status != requestexecution.StatusCompleted {
			continue
		}
		if !deliveryFailure && string(e.Status) != string(r.Status) {
			continue
		}
		uniqueWinner = e
		winnerCount++
	}

	if winnerCount == 1 && uniqueWinner != nil {
		return uniqueWinner, true
	}
	if latestChannelActive != nil {
		return latestChannelActive, false
	}
	return latestAnyActive, false
}

func isAbandonedRetryDecision(decision string) bool {
	switch decision {
	case "same_channel", "next_address", "next_model", "next_channel", "hedge_lost":
		return true
	default:
		return false
	}
}

func isExecutionUpstreamActive(r *ent.Request, e *ent.RequestExecution) bool {
	if e == nil || e.ChannelID <= 0 {
		return false
	}
	if e.Status == requestexecution.StatusCompleted || e.BillingDispatched {
		return true
	}
	if e.Selection != nil && e.Selection.Dispatch != "" {
		return e.Selection.Dispatch == objects.RequestExecutionDispatchStarted
	}
	if e.Failure != nil && e.Failure.ConfirmedUnsent {
		return false
	}
	if r.BillingDispatched != nil && !*r.BillingDispatched {
		return false
	}
	return true
}

func matchUniqueExecutionUsage(e *ent.RequestExecution, execs []*ent.RequestExecution, usages []*ent.UsageLog) *ent.UsageLog {
	if e == nil || len(usages) == 0 {
		return nil
	}
	execModel := strings.TrimSpace(e.ModelID)

	var byExec []*ent.UsageLog
	var legacy []*ent.UsageLog
	for _, u := range usages {
		if u.ProjectID != e.ProjectID || u.ChannelID != e.ChannelID || strings.TrimSpace(u.ModelID) != execModel {
			continue
		}
		if u.ExecutionID != nil {
			if *u.ExecutionID == e.ID {
				byExec = append(byExec, u)
			}
			continue
		}
		legacy = append(legacy, u)
	}

	if len(byExec) > 0 {
		if len(byExec) == 1 {
			return byExec[0]
		}
		return nil
	}
	if len(legacy) != 1 {
		return nil
	}

	// Refuse legacy fallback when competing executions exist for the same (channel, model)
	// on this request, preventing a failed attempt's usage from being attributed to the winner.
	sameChannelModelExecs := 0
	for _, other := range execs {
		if other.ProjectID == e.ProjectID && other.ChannelID == e.ChannelID && strings.TrimSpace(other.ModelID) == execModel {
			sameChannelModelExecs++
		}
	}
	if sameChannelModelExecs != 1 {
		return nil
	}
	return legacy[0]
}

func isValidUsageTokens(u *ent.UsageLog) bool {
	return u != nil && u.PromptTokens >= 0 && u.PromptCachedTokens >= 0 && u.PromptCachedTokens <= u.PromptTokens
}

type upstreamIdentityState int

const (
	upstreamIdentityUnknown upstreamIdentityState = iota
	upstreamIdentitySame
	upstreamIdentityDifferent
)

// compareUpstreamIdentity determines whether two executions on the same channel
// targeted the same upstream credential and endpoint. Never relies on channel_api_key_index
// because it is a 1-based configuration position that shifts after key reorder/replacement.
func compareUpstreamIdentity(prev, curr *ent.RequestExecution) upstreamIdentityState {
	if prev.ChannelID != curr.ChannelID {
		return upstreamIdentityDifferent
	}
	var prevKeyRef, currKeyRef string
	var prevUpstreamRef, currUpstreamRef string
	var prevWSEndpoint, currWSEndpoint string
	if prev.Selection != nil {
		prevKeyRef = strings.TrimSpace(prev.Selection.KeyRef)
		prevUpstreamRef = strings.TrimSpace(prev.Selection.UpstreamRef)
		prevWSEndpoint = strings.TrimSpace(prev.Selection.WebSocketEndpoint)
	}
	if curr.Selection != nil {
		currKeyRef = strings.TrimSpace(curr.Selection.KeyRef)
		currUpstreamRef = strings.TrimSpace(curr.Selection.UpstreamRef)
		currWSEndpoint = strings.TrimSpace(curr.Selection.WebSocketEndpoint)
	}

	if prevKeyRef != "" && currKeyRef != "" && prevKeyRef != currKeyRef {
		return upstreamIdentityDifferent
	}
	if prevUpstreamRef != "" && currUpstreamRef != "" && prevUpstreamRef != currUpstreamRef {
		return upstreamIdentityDifferent
	}
	if prevWSEndpoint != "" && currWSEndpoint != "" && prevWSEndpoint != currWSEndpoint {
		return upstreamIdentityDifferent
	}

	// Confirming same identity requires stable non-empty credential evidence on both turns
	// and consistent endpoint evidence (neither side carrying an unmatched upstream_ref).
	if prevKeyRef == "" || currKeyRef == "" {
		return upstreamIdentityUnknown
	}
	if (prevUpstreamRef == "") != (currUpstreamRef == "") {
		return upstreamIdentityUnknown
	}
	return upstreamIdentitySame
}

// isCacheReadConfirmedZero returns true only when persisted evidence confirms
// upstream explicitly reported a 0 cache read rather than omitting cache details.
// Write-cache counts and partial modality breakdowns do not prove cache read was 0.
func isCacheReadConfirmedZero(u *ent.UsageLog) bool {
	return u != nil && u.PromptCachedTokens == 0 && u.PromptCachedTokensReported != nil && *u.PromptCachedTokensReported
}

func applyBucketMetrics(stat *ChannelModelCacheRetentionStat, b *retentionSampleBuckets, rule *ChannelModelCacheRetentionRule) {
	stat.ValidSampleCount = b.validSampleCount
	stat.ActiveHitCount = b.activeHitCount
	stat.PartialHitCount = b.partialHitCount
	stat.InvalidationSampleCount = b.invalidationSampleCount
	stat.UnknownMissCount = b.unknownMissCount

	n := len(b.validHitGaps)
	if n == 0 {
		return
	}

	sortedHits := make([]float64, n)
	copy(sortedHits, b.validHitGaps)
	slices.Sort(sortedHits)

	var sum float64
	for _, g := range sortedHits {
		sum += g
	}
	avg := sum / float64(n)
	p90 := percentileLinear(sortedHits, 0.90)
	maxHitGap := sortedHits[n-1]

	stat.AvgHitGapSeconds = &avg
	stat.P90HitGapSeconds = &p90
	stat.MaxHitGapSeconds = &maxHitGap

	if n < rule.MinValidSamples {
		stat.SampleSufficient = false
		return
	}

	stat.SampleSufficient = true

	maxCap := float64(rule.MaxGapSeconds)
	minFloor := math.Min(maxCap, math.Max(float64(rule.MinIdleSeconds), math.Ceil(maxHitGap)))

	cand := math.Round((maxHitGap*1.2)/cacheRetentionTTLStepSec) * cacheRetentionTTLStepSec
	cand = math.Max(minFloor, math.Min(cand, maxCap))

	postMaxInvalidations := make([]float64, 0, len(b.invalidationGaps))
	for _, g := range b.invalidationGaps {
		if g > maxHitGap {
			postMaxInvalidations = append(postMaxInvalidations, g)
		}
	}
	if len(postMaxInvalidations) >= cacheRetentionMinInvalidations {
		slices.Sort(postMaxInvalidations)
		p25 := percentileLinear(postMaxInvalidations, 0.25)
		upper := math.Max(minFloor, math.Floor(p25*0.9))
		cand = math.Min(cand, upper)
	}

	est := int(math.Floor(cand))
	stat.EstimatedTtlSeconds = &est
}

// percentileLinear computes the p-th quantile (0 <= p <= 1) over a non-empty
// ascending slice using R-7 linear interpolation.
func percentileLinear(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 1 {
		return sorted[0]
	}
	idx := p * float64(n-1)
	loIdx := int(math.Floor(idx))
	hiIdx := int(math.Ceil(idx))
	if loIdx == hiIdx {
		return sorted[loIdx]
	}
	return sorted[loIdx] + (idx-float64(loIdx))*(sorted[hiIdx]-sorted[loIdx])
}

type sessionKind int

const (
	sessionKindNone sessionKind = iota
	sessionKindClient
	sessionKindThread
	sessionKindTrace
)

func resolveSessionParts(r *ent.Request, traceThreads map[int]int) (sessionKind, string, int, bool) {
	if r.ClientSessionID != nil {
		if s := strings.TrimSpace(*r.ClientSessionID); s != "" {
			return sessionKindClient, s, 0, true
		}
	}
	if r.RoutingThreadID != nil {
		if *r.RoutingThreadID > 0 {
			return sessionKindThread, "", *r.RoutingThreadID, true
		}
		// RoutingThreadID == 0 marks a standalone trace even if trace has a thread_id.
		if r.TraceID > 0 {
			return sessionKindTrace, "", r.TraceID, true
		}
		return sessionKindNone, "", 0, false
	}
	if r.TraceID > 0 {
		if thID := traceThreads[r.TraceID]; thID > 0 {
			return sessionKindThread, "", thID, true
		}
		return sessionKindTrace, "", r.TraceID, true
	}
	return sessionKindNone, "", 0, false
}

func resolveSessionKey(r *ent.Request, traceThreads map[int]int) (string, bool) {
	kind, strVal, intVal, ok := resolveSessionParts(r, traceThreads)
	if !ok {
		return "", false
	}
	switch kind {
	case sessionKindClient:
		return "session:" + strVal, true
	case sessionKindThread:
		return "thread:" + strconv.Itoa(intVal), true
	case sessionKindTrace:
		return "trace:" + strconv.Itoa(intVal), true
	default:
		return "", false
	}
}

func callerPrincipalKey(r *ent.Request) (string, bool) {
	switch r.Source {
	case request.SourceAPI:
		if r.APIKeyID <= 0 {
			return "", false
		}
		return "key:" + strconv.Itoa(r.APIKeyID), true
	case request.SourcePlayground:
		if r.UserID == nil || *r.UserID <= 0 {
			return "", false
		}
		return "user:" + strconv.Itoa(*r.UserID), true
	default:
		return "", false
	}
}

func matchesChannelFilters(meta channelMetadataView, tagSet, hostSet map[string]struct{}) bool {
	if len(tagSet) > 0 {
		matched := false
		for _, tag := range meta.tags {
			if _, ok := tagSet[tag]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(hostSet) > 0 {
		if meta.websiteHost == nil {
			return false
		}
		if _, ok := hostSet[*meta.websiteHost]; !ok {
			return false
		}
	}
	return true
}

func collectTraceIDs(reqs []*ent.Request) []int {
	seen := make(map[int]struct{})
	ids := make([]int, 0)
	for _, r := range reqs {
		if r.TraceID > 0 {
			if _, ok := seen[r.TraceID]; !ok {
				seen[r.TraceID] = struct{}{}
				ids = append(ids, r.TraceID)
			}
		}
	}
	return ids
}

func maxTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.After(*a) {
		return b
	}
	return a
}

func sliceToSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(values))
	for _, v := range values {
		s[v] = struct{}{}
	}
	return s
}
