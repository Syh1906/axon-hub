package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type responsesContinuation struct {
	store                *responsesSessionStore
	original             []byte
	clientBytes          int
	clientMode           string
	effective            []byte
	snapshotBody         []byte
	pageAdapted          bool
	holdHTTPHistory      bool
	pendingHTTPHistory   *responsesHTTPHistory
	previous             string
	historyItems         int
	input                []json.RawMessage
	parent               *shared.ResponsesSnapshot
	complete             bool
	retain               bool
	retentionBytes       int
	warmupCredit         int
	replaceInputAtCommit bool
	lane                 *shared.ResponsesLane
	firstOrigin          *shared.ResponsesOrigin
	recoveryOrigin       *shared.ResponsesOrigin
	adaptiveFull         bool
	owner                *shared.ResponsesRecord
	capture              *responsesCompletion
	refusedIdleMs        *int64
	refusedAgeMs         *int64
	refusedConnection    string
	refusedConnectionID  string
	refusedGeneration    uint64
	interrupted          bool
}

func newResponsesContinuation(store *responsesSessionStore, body []byte) *responsesContinuation {
	return responsesContinuationWithID(store, body, responsePreviousID(body))
}

func responsesContinuationWithID(store *responsesSessionStore, body []byte, previous string) *responsesContinuation {
	return &responsesContinuation{store: store, original: body, previous: previous, capture: &responsesCompletion{}}
}

type responsesAttemptTarget struct {
	origin     shared.ResponsesOrigin
	forwardsID bool
}

func prepareResponsesAttemptBody(ctx context.Context, p *PersistentOutboundTransformer, target responsesAttemptTarget) ([]byte, error) {
	return prepareResponsesAttemptBodyWithRequest(ctx, p, nil, target)
}

func prepareResponsesAttemptBodyWithRequest(ctx context.Context, p *PersistentOutboundTransformer, request *llm.Request, target responsesAttemptTarget) ([]byte, error) {
	c := p.state.ResponsesContinuation
	c.releaseCapture()
	c.capture = &responsesCompletion{}
	if c.previous == "" && (c.recoveryOrigin != nil || c.clientMode == "delta" || c.clientMode == "warmup") {
		c.capture.restoredBytes = len(c.original)
	}
	c.releaseRetention()
	c.snapshotBody = nil
	c.pageAdapted = false
	c.adaptiveFull = false
	c.parent = nil
	c.replaceInputAtCommit = false
	c.lane = shared.GetResponsesLane(ctx)
	body := c.original
	c.complete = c.previous == ""
	if c.previous != "" {
		if _, ok := shared.GetSessionScope(ctx); !ok {
			return nil, shared.ResponsesRecoveryError()
		}
		if lane := shared.GetResponsesLane(ctx); lane != nil {
			record := lane.Record()
			if record.ID == c.previous {
				c.owner = &record
			}
		} else if c.store != nil && c.owner == nil {
			c.owner = loadResponsesContinuationOwner(ctx, c)
		}
		nativeContinuation := c.recoveryOrigin == nil && c.owner != nil && target.forwardsID &&
			target.origin.Format == string(llm.APIFormatOpenAIResponseWebSocket) &&
			originMatches(c.owner.Origin, target.origin) && (c.lane != nil && c.lane.CanContinue(*c.owner) ||
			c.lane == nil && c.owner.Origin.Generation != 0)
		if nativeContinuation && c.lane != nil && c.owner.FullTurnsLeft > 0 && c.owner.Snapshot != nil && c.lane.CacheEnabled() {
			// Snapshot size includes item bookkeeping. Use that conservative
			// estimate before allocating the transcript, not a fixed peer cap.
			limit := c.owner.PeerMessageLimit
			if limit == 0 || int64(c.owner.Snapshot.Size()+len(body)) <= limit {
				c.adaptiveFull = true
				nativeContinuation = false
			}
		}
		if !nativeContinuation && c.lane == nil && c.owner != nil && c.owner.Snapshot == nil && c.owner.Origin.Generation != 0 {
			if err := c.loadHTTPSnapshot(ctx); err != nil {
				return nil, err
			}
		}
		if nativeContinuation {
			c.parent = c.owner.Snapshot
		} else if c.owner != nil && c.owner.Snapshot != nil {
			var err error
			c.parent = c.owner.Snapshot
			body, err = expandResponsesSnapshot(body, c.owner.Snapshot)
			if err != nil {
				return nil, err
			}
			c.capture.restoredBytes = len(body)
			c.complete = true
		} else {
			switch {
			case shared.IsResponsesWebSocket(ctx):
				// The same HTTP endpoint is not proof that it retained this
				// lane's history. Only a live socket can consume its bare ID.
				return nil, shared.ResponsesRecoveryError()
			case c.owner != nil:
				if !originMatches(c.owner.Origin, target.origin) || !target.forwardsID {
					return nil, shared.ResponsesRecoveryError()
				}
			case target.origin.Format != string(llm.APIFormatOpenAIResponse), !target.forwardsID:
				return nil, shared.ResponsesRecoveryError()
			default:
				if c.store != nil && c.store.known != nil {
					known, err := c.store.known(ctx, c.previous)
					if err != nil || known {
						return nil, shared.ResponsesRecoveryError()
					}
				}
				if c.firstOrigin != nil && !originMatches(*c.firstOrigin, target.origin) {
					return nil, shared.ResponsesRecoveryError()
				}
			}
		}
	}
	c.effective = body
	native := shared.IsResponsesWebSocket(ctx) && target.origin.Format == string(llm.APIFormatOpenAIResponseWebSocket)
	if c.complete && !native {
		c.snapshotBody = body
	}
	c.input = nil
	// Only Responses carries lossless input/output items for this recovery
	// contract. Converted providers must not certify missing native input.
	c.retain = c.lane != nil && c.lane.CacheEnabled() && (c.complete || c.parent != nil) &&
		responses.IsResponsesFormat(llm.APIFormat(target.origin.Format))
	if c.retain {
		// The lane already owns any expanded prefix. Reserve only the submitted
		// turn here; captureAttemptBody checks the actual rewritten input.
		size := len(responsesRawField(c.original, "input"))
		c.warmupCredit = c.lane.WarmupReservation()
		extra := max(0, size-c.warmupCredit)
		if size > 64<<20 || !c.lane.Budget().Replace(0, extra) {
			c.retain = false
			c.capture.reason = "capacity"
		} else {
			c.retentionBytes = extra
			c.capture.budget = c.lane.Budget()
		}
	}
	c.capture.metadataOnly = c.lane != nil && !c.retain
	return body, nil
}

func loadResponsesContinuationOwner(ctx context.Context, c *responsesContinuation) *shared.ResponsesRecord {
	if lane := shared.GetResponsesLane(ctx); lane != nil {
		record := lane.Record()
		if record.ID == c.previous {
			return &record
		}
		return nil
	}
	if c.store == nil {
		return nil
	}
	// For HTTP ingress the connection pool will check the scoped key, ID and
	// generation before writing. Load archived bodies only if replay is needed.
	if record := c.store.lookup(ctx, c.previous); record != nil && record.origin.Generation != 0 && record.origin.Format == string(llm.APIFormatOpenAIResponseWebSocket) && !record.complete {
		return &shared.ResponsesRecord{ID: c.previous, Origin: record.origin, PendingVideo: record.pendingVideo}
	}
	record, err := c.store.lookupOrLoad(ctx, c.previous)
	if err != nil {
		return nil
	}
	if record == nil {
		return nil
	}
	owner := &shared.ResponsesRecord{ID: c.previous, Origin: record.origin, PendingVideo: record.pendingVideo}
	if record.complete {
		owner.Snapshot = httpRecoverySnapshot(record)
	}
	return owner
}

// PrepareContinuationRecovery keeps the rejected attempt's route. In particular,
// a prefix matched by the WS pool already has complete input in c.original.
func (p *PersistentOutboundTransformer) PrepareContinuationRecovery(ctx context.Context) (bool, error) {
	s := p.state
	c := s.ResponsesContinuation
	if c == nil || c.recoveryOrigin != nil || currentWSProbe(ctx) != nil {
		return false, nil
	}
	if c.capture != nil && c.capture.trace != nil {
		if ws := c.capture.trace.Snapshot().WebSocket; ws != nil {
			c.refusedIdleMs = new(ws.IdleMs)
			c.refusedAgeMs = new(ws.AgeMs)
			c.refusedConnection = ws.Connection
			c.refusedConnectionID = ws.ConnectionID
			c.refusedGeneration = ws.Generation
		}
	}
	var channelID int
	var hasOrigin bool
	var origin shared.ResponsesOrigin
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		origin = attempt.Origin()
		hasOrigin = true
		channelID = origin.ChannelID
	} else if s.CurrentCandidate != nil && s.CurrentCandidate.Channel != nil {
		channelID = s.CurrentCandidate.Channel.ID
	}
	logRefused := func(recoverable bool, reason string) {
		fields := []log.Field{
			log.Int("channel_id", channelID),
			log.Bool("recoverable", recoverable),
		}
		if reason != "" {
			fields = append(fields, log.String("reason", reason))
		}
		if c.refusedIdleMs != nil {
			fields = append(fields, log.Int64("refused_idle_ms", *c.refusedIdleMs))
		}
		if c.refusedAgeMs != nil {
			fields = append(fields, log.Int64("refused_age_ms", *c.refusedAgeMs))
		}
		if c.refusedConnection != "" {
			fields = append(fields, log.String("refused_connection", c.refusedConnection))
		}
		if c.refusedConnectionID != "" {
			fields = append(fields, log.String("refused_connection_id", c.refusedConnectionID))
		}
		if c.refusedGeneration != 0 {
			fields = append(fields, log.Uint64("refused_generation", c.refusedGeneration))
		}
		log.Info(ctx, "Responses WS continuation rejected", fields...)
	}
	if s.BudgetStop != nil {
		logRefused(false, "budget_stopped")
		return false, s.BudgetStop
	}
	if !c.complete {
		if c.owner == nil || c.owner.ID != c.previous {
			logRefused(false, "owner_mismatch")
			return false, nil
		}
		if c.lane != nil {
			record := c.lane.Record()
			if record.Snapshot == nil || record != *c.owner {
				logRefused(false, "snapshot_unavailable")
				return false, nil
			}
		} else if c.owner.Snapshot == nil {
			if err := c.loadHTTPSnapshot(ctx); err != nil {
				logRefused(false, "snapshot_unavailable")
				if errors.Is(err, shared.ErrResponsesContinuationUnavailable) {
					return false, nil
				}
				return false, err
			}
		}
	}

	if lifecycle := streamLifecycleFromContext(ctx); lifecycle != nil {
		lifecycle.closeAttempt()
	}
	// Unlike an ordinary retry, recovery cannot substitute another credential.
	// If the original route left service, preserve the first refusal.
	replace, err := p.checkRetryChannel(ctx)
	if errors.Is(err, errChannelUnavailableForRetry) || replace {
		logRefused(false, "channel_unavailable")
		return false, nil
	}
	if err != nil {
		logRefused(false, "channel_check_error")
		return false, err
	}
	if !hasOrigin {
		logRefused(false, "missing_origin")
		return false, nil
	}
	logRefused(true, "")
	c.recoveryOrigin = &origin
	p.recordRetryDecision(ctx, "continuation_recovery")
	p.resetPassThroughStreamState()
	s.RequestExec = nil
	s.PassThroughApplied = false
	p.trackCurrentChannelSelection()
	return true, nil
}

func selectResponsesContinuationCandidate(ctx context.Context, p *PersistentOutboundTransformer, request *llm.Request) error {
	c := p.state.ResponsesContinuation
	if c == nil || c.previous == "" || c.recoveryOrigin != nil {
		return nil
	}
	if c.owner == nil {
		c.owner = loadResponsesContinuationOwner(ctx, c)
	}
	if c.owner == nil {
		return nil
	}
	if c.owner.Snapshot != nil {
		lane := shared.GetResponsesLane(ctx)
		if lane == nil || !lane.CanContinue(*c.owner) {
			return nil
		}
	}

	for index := p.state.CurrentCandidateIndex; index < len(p.state.ChannelModelsCandidates); index++ {
		candidate := p.state.ChannelModelsCandidates[index]
		if candidate == nil || candidate.Channel == nil || len(candidate.Models) == 0 {
			continue
		}
		if c.owner.Snapshot != nil && candidate.tierPreference > p.state.ChannelModelsCandidates[p.state.CurrentCandidateIndex].tierPreference {
			continue
		}
		for modelIndex := range candidate.Models {
			p.refreshCandidateAPIFormat(ctx, candidate, modelIndex, request)
			p.selectHTTPResponsesTransport(ctx, candidate, candidate.Models[modelIndex], request)
			origin := shared.ResponsesOrigin{
				ChannelID: candidate.Channel.ID,
				Format:    candidate.APIFormat,
				Model:     candidate.Models[modelIndex].ActualModel,
			}
			if !originMatches(c.owner.Origin, origin) {
				continue
			}
			p.state.CurrentCandidateIndex = index
			p.state.CurrentModelIndex = modelIndex
			p.state.CurrentCandidate = candidate
			p.wrapped = selectOutboundForCandidate(candidate)
			return nil
		}
	}
	return nil
}

func (c *responsesContinuation) releaseRetention() {
	if c.lane != nil && c.retentionBytes > 0 {
		c.lane.Budget().Replace(c.retentionBytes, 0)
	}
	c.retentionBytes = 0
}

func originMatches(owner, target shared.ResponsesOrigin) bool {
	return owner.ChannelID == target.ChannelID && owner.Format == target.Format && owner.Model == target.Model &&
		(target.Endpoint == "" || owner.Endpoint == target.Endpoint) && (target.Auth == "" || owner.Auth == target.Auth)
}

func forwardsResponsesID(outbound transformer.Outbound) bool {
	if finalizer, ok := outbound.(transformer.TransportRequestFinalizer); ok {
		probe := finalizer.FinalizeTransportRequest(&httpclient.Request{Body: []byte(`{"previous_response_id":"probe"}`)})
		return probe != nil && gjson.GetBytes(probe.Body, "previous_response_id").String() == "probe"
	}
	return outbound.APIFormat() == llm.APIFormatOpenAIResponseWebSocket
}

func prepareResponsesAttempt(ctx context.Context, p *PersistentOutboundTransformer, request *llm.Request, credentialUnavailable bool) (*llm.Request, error) {
	if p.state.ResponsesContinuation == nil {
		return request, nil
	}
	if err := selectResponsesContinuationCandidate(ctx, p, request); err != nil {
		return nil, err
	}
	origin := shared.ResponsesOrigin{ChannelID: p.GetCurrentChannel().ID, Format: string(p.wrapped.APIFormat()), Model: request.Model}
	if p.state.CurrentCandidate.APIFormat != "" {
		origin.Format = p.state.CurrentCandidate.APIFormat
	}
	c := p.state.ResponsesContinuation
	lane := shared.GetResponsesLane(ctx)
	candidate := p.state.CurrentCandidate
	forwardsID := forwardsResponsesID(p.wrapped)
	credentialChanged := false
	if lane != nil && c.owner != nil && c.owner.Snapshot != nil && candidate.continuationStrict {
		// A live socket may still carry a credential removed from the channel.
		// Restore before transformation/hooks, rather than sending its old ID or
		// failing later after the complete lane history was already recovered.
		credentialChanged = credentialUnavailable
		forwardsID = forwardsID && !credentialChanged
	}
	body, err := prepareResponsesAttemptBodyWithRequest(ctx, p, request, responsesAttemptTarget{origin: origin, forwardsID: forwardsID})
	if err != nil {
		return nil, err
	}
	if !c.complete && c.owner != nil && c.owner.PendingVideo && request.ResponsesMedia.VideoExecution != "client" {
		return nil, fmt.Errorf("%w: missing client video result for parent call_id", transformer.ErrInvalidRequest)
	}
	if request.ResponsesMedia.Feature() != "" {
		// HTTP 在选路之前展开历史，原始父 ID 仍约束媒体的来源。
		if id, _ := ctx.Value(responsesPreviousIDContextKey{}).(string); id != "" && c.previous == "" {
			if c.store != nil {
				if prev := c.store.lookup(ctx, id); prev != nil && prev.origin.ChannelID != 0 {
					c.owner = &shared.ResponsesRecord{ID: id, Origin: prev.origin}
				}
			}
			if c.owner == nil && (!candidate.continuationStrict || candidate.continuationUpstreamRef == "") {
				return nil, shared.ResponsesRecoveryError()
			}
		}
		if c.previous != "" && c.owner == nil {
			return nil, shared.ResponsesRecoveryError()
		}
		if c.owner != nil && (c.owner.Origin.ChannelID != origin.ChannelID || c.owner.Origin.Model != origin.Model) {
			return nil, c.mediaOriginError()
		}
		if !c.complete && c.owner != nil && c.owner.Snapshot == nil && request.ResponsesMedia.VideoExecution == "client" {
			if err := c.loadHTTPSnapshot(ctx); err != nil {
				return nil, err
			}
			c.parent = c.owner.Snapshot
		}
	}
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		attempt.SetOrigin(origin)
	}
	if !p.state.ResponsesContinuation.complete || p.state.ResponsesContinuation.previous == "" {
		return request, nil
	}
	if c.owner == nil || c.owner.Snapshot == nil {
		return nil, shared.ResponsesRecoveryError()
	}
	parsed, err := responses.RestoredRequest(body, c.owner.Snapshot.ItemCount())
	if err != nil {
		return nil, err
	}
	cloned := *request
	cloned.Messages = append(parsed.Messages, request.Messages...)
	cloned.ProviderExtensions = parsed.ProviderExtensions
	cloned.ResponsesMedia = parsed.ResponsesMedia
	if lane != nil {
		// Restored history can itself contain account-bound media even
		// when this turn only adds text.
		candidate.continuationStrict = request.ResponsesMedia.Feature() != "" || cloned.ResponsesMedia.Feature() != ""
		if credentialChanged {
			lane.RetireLeases()
		}
	}
	applyRecoveredReasoning(&cloned, parsed)
	return &cloned, nil
}

// 模型后缀优先于历史中的固定档位。恢复持续推理时必须清除自动补入的固定档位。
func applyRecoveredReasoning(req, restored *llm.Request) {
	if restored.HasPersistentReasoning() {
		req.ReasoningEffort, req.ReasoningBudget = "", nil
		return
	}
	if req.TransformerMetadata[autoEffortApplied] != true && restored.ReasoningEffort != "" {
		req.ReasoningEffort, req.ReasoningBudget = restored.ReasoningEffort, restored.ReasoningBudget
	}
}

func effectiveResponsesRequestBody(state *PersistenceState) []byte {
	if state.ResponsesContinuation != nil && state.ResponsesContinuation.effective != nil {
		return state.ResponsesContinuation.effective
	}
	if state.LlmRequest.RawRequest != nil && len(state.LlmRequest.RawRequest.Body) > 0 {
		return state.LlmRequest.RawRequest.Body
	}
	if state.RawRequest != nil && len(state.RawRequest.JSONBody) > 0 {
		return state.RawRequest.JSONBody
	}
	if state.RawRequest != nil {
		return state.RawRequest.Body
	}
	return nil
}

func verifyResponsesAttempt(p *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("verify_responses_continuation", func(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
		c := p.state.ResponsesContinuation
		if c == nil {
			return request, nil
		}
		origin := shared.ResponsesOrigin{ChannelID: p.GetCurrentChannel().ID, Endpoint: request.URL, Format: request.APIFormat, Model: p.GetCurrentModelID(), Auth: responses.ContinuationAuthIdentity(request)}
		if model := gjson.GetBytes(request.Body, "model").String(); model != "" {
			origin.Model = model
		}
		if c.adaptiveFull || c.recoveryOrigin != nil {
			// Recheck the actual destination after plugin and channel overrides.
			if c.recoveryOrigin != nil && !c.recoveryOrigin.SameEndpoint(origin) {
				return nil, shared.ResponsesRecoveryError()
			}
			if c.adaptiveFull && !c.owner.Origin.SameEndpoint(origin) {
				// An ordinary origin change also requires full history, but
				// must not inherit the previous endpoint's refusal streak.
				c.adaptiveFull = false
			}
			if id := gjson.GetBytes(request.Body, "previous_response_id"); id.Exists() {
				if id.Type != gjson.Null && (id.Type != gjson.String || id.Str != "") {
					return nil, shared.ResponsesRecoveryError()
				}
				body, err := sjson.DeleteBytes(request.Body, "previous_response_id")
				if err != nil {
					return nil, err
				}
				request.Body = body
			}
		}
		if c.complete && c.previous != "" && c.owner != nil && origin.ChannelID != c.owner.Origin.ChannelID &&
			gjson.GetBytes(request.Body, "previous_response_id").String() == c.previous {
			// The full input already contains this history. A later template must
			// not put the old provider's response ID back on a different channel.
			body, err := sjson.DeleteBytes(request.Body, "previous_response_id")
			if err != nil {
				return nil, err
			}
			request.Body = body
		}
		if c.previous != "" && !c.complete {
			if gjson.GetBytes(request.Body, "previous_response_id").String() != c.previous || !forwardsResponsesID(p.wrapped) {
				return nil, shared.ResponsesRecoveryError()
			}
			changedOrigin := c.owner != nil && !originMatches(c.owner.Origin, origin)
			lostSocket := c.owner != nil && c.lane != nil && origin.Format == string(llm.APIFormatOpenAIResponseWebSocket) && !c.lane.CanContinue(*c.owner)
			if changedOrigin || lostSocket {
				if c.lane == nil && c.owner != nil && c.owner.Snapshot == nil && c.owner.Origin.Generation != 0 {
					if err := c.loadHTTPSnapshot(ctx); err != nil {
						return nil, err
					}
				}
				if c.owner == nil || c.owner.Snapshot == nil {
					return nil, shared.ResponsesRecoveryError()
				}
				body, err := expandResponsesSnapshot(request.Body, c.owner.Snapshot)
				if err != nil {
					return nil, err
				}
				if err := p.restoreMedia(request.Body, body, c.owner.Snapshot); err != nil {
					return nil, err
				}
				request.Body = body
				c.capture.restoredBytes = len(body)
				c.complete, c.parent = true, c.owner.Snapshot
				c.effective = body
				if c.lane != nil {
					// Late recovery (after plugin/header overrides) must release
					// the same old-ID binding as recovery during preparation.
					// The execution gate still protects requests that retain an ID.
					p.state.CurrentCandidate.continuationStrict = p.media.Feature() != ""
				}
			} else if c.firstOrigin != nil && !originMatches(*c.firstOrigin, origin) {
				return nil, shared.ResponsesRecoveryError()
			}
		}
		if c.firstOrigin == nil {
			c.firstOrigin = &origin
		}
		if responses.IsResponsesFormat(llm.APIFormat(request.APIFormat)) {
			c.captureAttemptBody(request.Body)
		}
		if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
			if c.owner != nil && originMatches(c.owner.Origin, origin) && gjson.GetBytes(request.Body, "previous_response_id").Exists() {
				origin.Generation = c.owner.Origin.Generation
			}
			attempt.SetOrigin(origin)
		}
		return request, nil
	})
}

func (c *responsesContinuation) captureAttemptBody(body []byte) {
	if c.complete && !gjson.GetBytes(body, "previous_response_id").Exists() {
		c.snapshotBody = body
	}
	// Validate the input that survived provider and channel rewrites.
	c.effective = body
	if c.retain && c.lane != nil {
		c.replaceInputAtCommit = false
		input := responsesRawField(body, "input")
		retainedBytes := len(input)
		var items []json.RawMessage
		if len(input) <= 64<<20 && c.complete && c.owner != nil && c.owner.Snapshot != nil {
			c.parent = nil
			if suffix, ok := retainedResponsesSuffix(gjson.ParseBytes(input), c.owner.Snapshot); ok {
				c.parent, items = c.owner.Snapshot, suffix
				retainedBytes = rawResponseSessionValuesSize(suffix)
			}
		}
		extra := max(0, retainedBytes-c.warmupCredit)
		if len(input) > 64<<20 || !c.lane.Budget().Replace(c.retentionBytes, extra) {
			c.releaseRetention()
			c.input = nil
			// A rewritten full input still exists in the outgoing request. Do
			// not allocate a second retained copy before the turn succeeds.
			c.replaceInputAtCommit = c.complete && c.owner != nil && c.owner.Snapshot != nil && c.parent == nil && retainedBytes <= 64<<20
			c.retain = c.replaceInputAtCommit
			if !c.retain {
				c.capture.reason = "capacity"
				c.capture.metadataOnly = true
			}
		} else {
			c.retentionBytes = extra
			if c.complete && c.parent != nil {
				c.input = items
			} else if c.warmupCredit > 0 {
				// The original warmup must survive a local refusal. Avoid keeping
				// a second copy of that input for the lifetime of the stream.
				c.replaceInputAtCommit = true
			} else {
				c.input = responseSessionInputItems(input)
			}
		}
	}
}

// restoreNativeContinuation is invoked only after checkout proved no frame was
// written. It reuses the plugin-adjusted turn and its original execution.
func (p *PersistentOutboundTransformer) restoreNativeContinuation(ctx context.Context, raw *httpclient.Request) error {
	s := p.state
	c := s.ResponsesContinuation
	record := *c.owner
	if c.lane != nil {
		record = c.lane.Record()
		if record.Snapshot != c.owner.Snapshot {
			return shared.ResponsesRecoveryError()
		}
	} else if record.Snapshot == nil {
		if err := c.loadHTTPSnapshot(ctx); err != nil {
			return err
		}
		record = *c.owner
	}
	if record.ID != c.previous || record.Origin != c.owner.Origin || record.Snapshot == nil ||
		gjson.GetBytes(raw.Body, "previous_response_id").String() != record.ID {
		return shared.ResponsesRecoveryError()
	}
	delta := raw.Body
	if c.pageAdapted {
		// 连接失效时从适配前的增量重新展开，其他传输字段沿用最终请求。
		var err error
		delta, err = sjson.SetRawBytes(delta, "input", []byte(gjson.GetBytes(c.effective, "input").Raw))
		if err != nil {
			return err
		}
	}
	body, err := expandResponsesSnapshot(delta, record.Snapshot)
	if err != nil {
		return err
	}
	restoredBytes := len(body)
	body, err = p.prepareResponsesReasoning(body)
	if err != nil {
		return err
	}
	neutral := body
	if ch := p.GetCurrentChannel(); ch.Settings != nil && ch.Settings.TransformOptions.CodexPageContextCompatibility {
		body, err = normalizeCodexPageContext(body)
		if err != nil {
			return err
		}
	}
	restored := *raw
	restored.Body, restored.JSONBody = body, body
	if err := p.restoreMedia(delta, body, record.Snapshot); err != nil {
		return errors.Join(errResponsesHistoryRejected, err)
	}
	if p.media.Feature() != "" {
		if err := p.validateNativeMedia(&restored); err != nil {
			return errors.Join(errResponsesHistoryRejected, err)
		}
	}
	if !s.budgetUnreserved && s.APIKey != nil {
		service := s.UsageLogService.BudgetService
		quote, quoteErr := service.Quote(ctx, s.RequestExec, s.LlmRequest, &restored, estimatePromptTokens(s.LlmRequest))
		if err := service.ResizeQuotedAttempt(ctx, s.RequestExec.ID, quote, quoteErr); err != nil {
			denied, ok := errors.AsType[*biz.BudgetDenied](err)
			if !ok {
				denied = &biz.BudgetDenied{Reason: "accounting_unavailable"}
			}
			if !denied.CandidateOnly {
				s.BudgetStop = denied
			}
			return denied
		}
	}
	if err := s.RequestService.UpdateRecoveredExecutionBody(ctx, s.RequestExec, body); err != nil {
		return fmt.Errorf("record recovered Responses request: %w", err)
	}
	raw.Body, raw.JSONBody = body, body
	c.complete, c.parent = true, record.Snapshot
	c.captureAttemptBody(neutral)
	if c.capture != nil {
		c.capture.restoredBytes = restoredBytes
	}
	s.CurrentCandidate.continuationStrict = p.media.Feature() != ""
	s.ExecutionTransport.mu.Lock()
	s.ExecutionTransport.bytes = len(body)
	if transfer := s.RequestExec.Selection.Transfer; transfer != nil {
		updated := *transfer
		updated.RestoredBytes, updated.History = new(restoredBytes), "restored"
		s.RequestExec.Selection.Transfer = &updated
	}
	s.ExecutionTransport.mu.Unlock()
	return nil
}

func (c *responsesContinuation) loadHTTPSnapshot(ctx context.Context) error {
	if c.store == nil {
		return shared.ResponsesRecoveryError()
	}
	loaded, err := c.store.lookupOrLoad(ctx, c.previous)
	if err != nil {
		return err
	}
	if loaded == nil || !loaded.complete || loaded.origin != c.owner.Origin {
		return shared.ResponsesRecoveryError()
	}
	c.owner.Snapshot = httpRecoverySnapshot(loaded)
	return nil
}

func httpRecoverySnapshot(record *responsesSessionRecord) *shared.ResponsesSnapshot {
	input, _ := normalizeResponseSessionItems(record.input)
	output, _ := normalizeResponseSessionItems(record.output)
	return shared.NewResponsesSnapshot(nil, input, output)
}
