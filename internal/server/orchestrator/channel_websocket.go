package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/authz/identity"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/clientsession"
	"github.com/looplj/axonhub/internal/pkg/requestpayload"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type (
	wsProbeKey struct{}
	wsProbe    struct {
		mu      sync.Mutex
		channel *biz.Channel
		release func()
		result  biz.ChannelWebSocketEvidence
	}
)

func currentWSProbe(ctx context.Context) *wsProbe {
	probe, _ := ctx.Value(wsProbeKey{}).(*wsProbe)
	return probe
}

func (probe *wsProbe) record(result biz.ChannelWebSocketEvidence) {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.result = result
}

func (probe *wsProbe) outcome() biz.ChannelWebSocketEvidence {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return probe.result
}

var errNoWSEndpoint = errors.New("no eligible Responses endpoint for WebSocket verification")

func (p *TestChannelOrchestrator) webSocketChannel(ctx context.Context, id objects.GUID, model string) (*biz.Channel, string, error) {
	if err := authz.RequireScope(ctx, scopes.ScopeWriteChannels); err != nil {
		return nil, "", err
	}
	if identity.IsPlugin(ctx) {
		return nil, "", xerrors.ForbiddenError("channel testing is not available to plugins")
	}
	ch, err := p.channelService.WebSocketTestChannel(ctx, id.ID)
	if err != nil {
		return nil, "", err
	}
	entry, ok := ch.GetModelEntries()[model]
	if !ok {
		entry, ok = ch.GetDirectModelEntries()[model]
	}
	if !ok {
		return nil, "", errors.New("model is not configured on this channel")
	}
	return ch, entry.ActualModel, nil
}

func (p *TestChannelOrchestrator) WebSocketEvidence(ctx context.Context, id objects.GUID, model string) (*biz.ChannelWebSocketEvidence, error) {
	ch, actual, err := p.webSocketChannel(ctx, id, model)
	if err != nil {
		return nil, err
	}
	result, err := p.channelService.LoadWebSocketEvidence(ctx, ch, actual)
	return &result, err
}

func (p *TestChannelOrchestrator) VerifyChannelWebSocket(ctx context.Context, id objects.GUID, model string, reuse bool) (*biz.ChannelWebSocketEvidence, error) {
	ch, actual, err := p.webSocketChannel(ctx, id, model)
	if err != nil {
		return nil, err
	}
	if reuse {
		result, err := p.channelService.LoadWebSocketEvidence(ctx, ch, actual)
		if err != nil {
			return nil, err
		}
		if result.State == "verified" {
			return &result, nil
		}
	}
	if len(ch.GetEnabledAPIKeys()) <= 1 {
		limited, err := p.channelService.LoadWebSocketProbeRateLimit(ctx, ch, actual)
		if err != nil {
			return nil, err
		}
		if limited != nil {
			return limited, nil
		}
	}
	run := func() (*biz.ChannelWebSocketEvidence, error) {
		probe := &wsProbe{channel: ch, result: biz.ChannelWebSocketEvidence{Model: actual, State: "unknown", Stage: "preparation", Reason: "not_dispatched", Source: "probe"}}
		defer func() {
			if probe.release != nil {
				probe.release()
			}
		}()
		ctx := context.WithValue(ctx, wsProbeKey{}, probe)
		_, err := p.TestChannel(ctx, id, &model, nil)
		if err != nil && !errors.Is(err, errNoWSEndpoint) {
			return nil, err
		}
		result := probe.outcome()
		return &result, nil
	}
	return p.channelService.RunWebSocketProbe(ctx, ch, actual, run)
}

// Background jobs require the HTTP response lifecycle. Check the original
// request and channel rewrites before choosing the transport or preserving an ID.
func canUseHTTPResponsesSocket(body []byte, ch *biz.Channel) bool {
	if gjson.GetBytes(body, "background").Bool() {
		return false
	}
	return !channelRewritesBackground(ch)
}

func channelRewritesBackground(ch *biz.Channel) bool {
	return slices.ContainsFunc(ch.GetBodyOverrideOperations(), func(op objects.OverrideOperation) bool {
		return op.Path == "background" || op.To == "background"
	})
}

func (p *PersistentOutboundTransformer) selectHTTPResponsesTransport(ctx context.Context, c *ChannelModelsCandidate, entry biz.ChannelModelEntry, req *llm.Request) {
	if !shared.IsResponsesAPI(ctx) || shared.IsResponsesWebSocket(ctx) || c.APIFormat != string(llm.APIFormatOpenAIResponse) ||
		p.state.ChannelService == nil || req.APIFormat != llm.APIFormatOpenAIResponse {
		return
	}
	mode := c.Channel.ResponsesTransportMode()
	if mode == objects.ResponsesTransportAuto {
		scope, ok := shared.GetSessionScope(ctx)
		if !ok || scope == "" || !c.Channel.SessionReuseEnabled() {
			return
		}
	}
	if turn := p.state.ResponsesContinuation; turn != nil {
		if req.PreviousResponseID != nil {
			if owner := turn.owner; owner == nil || owner.Snapshot == nil && owner.Origin.Format == string(llm.APIFormatOpenAIResponse) {
				return
			}
		}
		if gjson.GetBytes(turn.original, "background").Bool() || mode == objects.ResponsesTransportAuto && channelRewritesBackground(c.Channel) {
			return
		}
	}
	ws := llm.APIFormatOpenAIResponseWebSocket
	if req.ResponsesMedia.Feature() != "" {
		mapped := *req
		mapped.Model = entry.ActualModel
		req = &mapped
	}
	if c.Channel.Outbounds[string(ws)] == nil || channelProtocolRejection(c.Channel, req, ws) != "" {
		return
	}
	formats := biz.ForcedAPIFormatsForCandidate(c.Channel, []biz.ChannelModelEntry{entry}, p.GetRequestedModel())
	if len(formats) != 0 && !slices.Contains(formats, string(ws)) {
		return
	}
	// This cheap check nominates the transport. configureWebSocket checks the
	// exact model, endpoint and credential after all overrides have run.
	var owner *shared.ResponsesRecord
	if turn := p.state.ResponsesContinuation; turn != nil {
		owner = turn.owner
	}
	if owner != nil && owner.Origin.ChannelID == c.Channel.ID && owner.Origin.Model == entry.ActualModel &&
		owner.Origin.Format == string(ws) && owner.Origin.Generation != 0 {
		c.APIFormat = string(ws)
		return
	}
	if mode != objects.ResponsesTransportAuto || p.state.ChannelService.LatestWebSocketEvidence(c.Channel, entry.ActualModel).State == "verified" {
		c.APIFormat = string(ws)
	}
}

func (p *PersistentOutboundTransformer) configureWebSocket(ctx context.Context, raw *httpclient.Request, execution *ent.RequestExecution) error {
	sel := execution.Selection
	if sel == nil {
		return nil
	}
	probe := currentWSProbe(ctx)
	if !shared.IsResponsesAPI(ctx) && !shared.IsResponsesWebSocket(ctx) {
		return nil
	}
	ch := p.GetCurrentChannel()
	if ch == nil || p.state.ChannelService == nil {
		return nil
	}
	mode := ch.ResponsesTransportMode()
	httpClient := !shared.IsResponsesWebSocket(ctx)
	if raw.APIFormat != string(llm.APIFormatOpenAIResponseWebSocket) && (probe == nil || !responses.IsResponsesFormat(llm.APIFormat(raw.APIFormat))) {
		if probe != nil || mode != objects.ResponsesTransportWSOnly {
			return nil
		}
		turn := p.state.ResponsesContinuation
		if httpClient && (gjson.GetBytes(raw.Body, "background").Bool() || turn != nil && gjson.GetBytes(turn.original, "background").Bool()) {
			return nil
		}
		return &llm.ResponseError{StatusCode: http.StatusUnprocessableEntity, Cause: httpclient.ErrRequestNotSent, Detail: llm.ErrorDetail{
			Type: "invalid_request_error", Code: "no_compatible_endpoint", Message: "This channel requires a compatible Responses WebSocket endpoint",
		}}
	}
	background := httpClient && gjson.GetBytes(raw.Body, "background").Bool()
	actual := gjson.GetBytes(raw.Body, "model").String()
	if actual == "" {
		actual = p.GetCurrentModelID()
	}
	key := biz.WebSocketScope{ChannelID: ch.ID, Profile: ch.WebSocketProfile(), Model: actual, EndpointRef: biz.ResponsesUpstreamRef(raw.URL, raw.Headers), CredentialRef: responses.WebSocketCredentialIdentity(raw)}
	credential := biz.SafeWebSocketCredential(sel.KeyRemark, sel.KeyHint)
	service := p.state.ChannelService
	policy := &httpclient.ResponsesWebSocketPolicy{Probe: probe != nil}
	if httpClient && probe == nil {
		policy.LargeHistoryMode = resolveResponsesWSLargeHistoryMode(ctx, p.state, raw.Headers)
		if shouldDeferWSImageOptimization(ctx, p.state, p.media.Feature(), raw.APIFormat, raw.Headers) && p.state.Request != nil && p.state.RequestService != nil {
			projectID, channelID := p.state.Request.ProjectID, ch.ID
			reqService := p.state.RequestService
			execTransport := p.state.ExecutionTransport
			phaseTiming := p.state.PhaseTiming
			hasProxy := p.state.Proxy != nil
			httpClientForChannel := ch.HTTPClient
			recordOpt := func(stats requestpayload.Optimization, elapsed time.Duration) {
				if execTransport != nil {
					execTransport.recordImageOptimization(stats, elapsed)
				} else {
					phaseTiming.addImageOptimize(elapsed)
				}
			}
			policy.OptimizeBeforeWrite = func(optCtx context.Context, frame []byte) []byte {
				optStart := time.Now()
				// Use ephemeral optimization so json.Encoder's pooled buffer is never
				// retained inside the request-scoped bodyInspection cache.
				out, stats := reqService.OptimizeEphemeralRequestImages(optCtx, projectID, channelID, frame)
				recordOpt(stats, time.Since(optStart))
				return out
			}
			policy.OptimizeHTTPBody = func(optCtx context.Context, httpReq *httpclient.Request) *httpclient.Request {
				// OptimizeHTTPBody only runs on actual HTTP dispatch (direct HTTP or WS fallback),
				// so upload estimation applies whenever no per-request proxy override is active.
				updated, _ := applyHTTPImageOptimization(
					optCtx, reqService, projectID, channelID,
					!hasProxy, httpClientForChannel, httpReq, recordOpt,
				)
				return updated
			}
		}
	}
	turn, _ := contexts.GetResponsesWebSocketTurn(ctx)
	policy.NamedStream = turn.StreamIDHash != ""
	legacyHandshake := ch.Settings != nil && ch.Settings.ResponsesHandshakeLegacy != nil && *ch.Settings.ResponsesHandshakeLegacy
	if ch.Settings != nil {
		policy.HeartbeatMode = string(ch.Settings.ResponsesHeartbeat)
		if policy.HeartbeatMode != "" && policy.HeartbeatMode != "off" {
			digest := sha256.Sum256([]byte(strconv.Itoa(key.ChannelID) + "\x00" + key.EndpointRef + "\x00" + key.CredentialRef))
			policy.HeartbeatScope = hex.EncodeToString(digest[:])
		}
		policy.HTTPDisabled = (mode == objects.ResponsesTransportWSOnly && !background) || slices.Contains(ch.Settings.DisabledEndpoints, string(llm.APIFormatOpenAIResponse))
	}
	raw.ResponsesWebSocket = policy
	sel.WebSocketProfile, sel.WebSocketEndpoint, sel.WebSocketIdentity = key.Profile, key.EndpointRef, key.CredentialRef
	started, executionID := execution.CreatedAt, execution.ID
	source := "traffic"
	if probe != nil {
		source = "probe"
		sel.WebSocketProbe = true
	}
	endpoint := raw.URL
	storeEvidence := sel.ObserveWebSocket()
	policy.ObserveFailure = sel.ObserveWebSocketFailure()
	mappedModel := p.GetCurrentModelID()
	policy.Observe = func(observation httpclient.WebSocketObservation) {
		result := service.RecordWebSocketObservation(key, mappedModel, endpoint, credential, source, started, executionID, observation)
		storeEvidence(&result)
		if probe != nil {
			probe.record(result)
		}
	}
	if probe != nil {
		_, policy.HandshakeTimeout = service.WebSocketDecision(key, legacyHandshake)
		return nil
	}
	policy.BeginDial = func(dialCtx context.Context) (func(httpclient.WebSocketObservation), error) {
		return service.BeginWebSocketDial(dialCtx, key, !legacyHandshake && policy.HandshakeTimeout > 0)
	}
	c := p.state.ResponsesContinuation
	if c != nil && c.recoveryOrigin != nil {
		policy.SkipPrefixMatch = true
		policy.VerifiedHTTP, policy.NativeOnly = httpClient, true
		_, policy.HandshakeTimeout = service.WebSocketDecision(key, legacyHandshake)
		return p.configureRestoredFallback(raw, *c.recoveryOrigin)
	}
	// Proactive expansion starts an independent request, not a retry
	// of a rejected delta. Keep normal endpoint and cooldown decisions.
	policy.SkipPrefixMatch = !httpClient && c != nil && c.complete && c.previous != ""
	if httpClient {
		switch mode {
		case objects.ResponsesTransportPreferWS:
			policy.HTTPReason, policy.HandshakeTimeout = service.WebSocketTrafficDecision(key, legacyHandshake)
		case objects.ResponsesTransportWSOnly:
			_, policy.HandshakeTimeout = service.WebSocketDecision(key, legacyHandshake)
		default:
			if scope, ok := shared.GetSessionScope(ctx); !ok || strings.TrimSpace(scope) == "" {
				policy.HTTPReason = "websocket_unverified"
			} else {
				policy.HTTPReason, policy.HandshakeTimeout = service.WebSocketDecision(key, legacyHandshake)
			}
		}
		if background {
			policy.HTTPReason = "background_requires_http"
		}
		policy.VerifiedHTTP = policy.HTTPReason == ""
		// The HTTP request may carry a stored response ID owned by a different
		// transport. Only the original socket can consume its own ID.
		if id := gjson.GetBytes(raw.Body, "previous_response_id").String(); id != "" {
			c := p.state.ResponsesContinuation
			if c == nil || c.owner == nil || c.owner.ID != id || c.owner.Origin.Generation == 0 ||
				c.owner.Origin.Format != string(llm.APIFormatOpenAIResponseWebSocket) {
				policy.VerifiedHTTP = false
				policy.HTTPReason = "continuation_uses_http_origin"
			} else {
				if policy.HTTPReason == "background_requires_http" {
					return shared.ResponsesRecoveryError()
				}
				// A WS continuation ID is unsafe on the HTTP fallback.
				policy.NativeOnly = true
				// Its scoped response ID and generation are direct evidence of a
				// previously completed turn. Checkout rechecks the live socket.
				policy.HTTPReason, policy.VerifiedHTTP = "", true
				policy.RestoreBeforeWrite = p.restoreWebSocketContinuation
				return nil
			}
		}
	}
	if c != nil && !c.complete && c.owner != nil && c.owner.Snapshot != nil && c.lane != nil &&
		c.owner.ID == c.previous && gjson.GetBytes(raw.Body, "previous_response_id").String() == c.previous {
		if attempt := shared.GetResponsesAttempt(ctx); attempt != nil && c.owner.Origin == attempt.Origin() {
			// Only the owning native channel can use this ID. Checkout decides
			// whether it can send the delta or needs the lane's complete copy.
			policy.NativeOnly = true
			policy.RestoreBeforeWrite = p.restoreWebSocketContinuation
			_, policy.HandshakeTimeout = service.WebSocketDecision(key, legacyHandshake)
			return nil
		}
	}
	configureResponsesHTTPHeaders(ch, policy)
	if p.media.Feature() != "" {
		httpURL := p.responsesHTTPURL()
		if httpURL != "" && biz.ResponsesUpstreamRef(httpURL, raw.Headers) != key.EndpointRef {
			// 文件授权和会话来源按本次 WS 目标核对，不能改发到另一个地址。
			policy.HTTPDisabled = true
			policy.NativeOnly = true
			return nil
		}
	}
	if contexts.GetSourceOrDefault(ctx, request.SourceAPI) == request.SourceTest {
		policy.HTTPURL = p.responsesHTTPURL()
		return nil
	}
	entry := p.state.CurrentCandidate.Models[p.state.CurrentModelIndex]
	if !ch.WebSocketHTTPAllowed([]biz.ChannelModelEntry{entry}, p.GetRequestedModel()) {
		policy.HTTPDisabled = true
		return nil
	}
	policy.HTTPURL = p.responsesHTTPURL()
	if policy.HTTPURL != "" && policy.HTTPURL != raw.URL {
		httpRef := biz.ResponsesUpstreamRef(policy.HTTPURL, raw.Headers)
		if httpRef != key.EndpointRef {
			ref := p.state.CurrentCandidate.continuationUpstreamRef
			if ref == "" && c != nil && c.owner != nil && c.owner.Origin.Endpoint != "" {
				ref = biz.ResponsesUpstreamRef(c.owner.Origin.Endpoint, raw.Headers)
			}
			if ref != "" && containsOpaqueResponsesInput(raw.Body) {
				switch ref {
				case key.EndpointRef:
					policy.HTTPDisabled = true
					policy.NativeOnly = true
					policy.HTTPURL = ""
					return nil
				case httpRef:
					policy.HTTPReason = "continuation_uses_http_origin"
					return nil
				default:
					return shared.ResponsesRecoveryError()
				}
			}
		}
	}
	if c != nil && !c.complete && c.lane != nil && c.owner != nil && c.previous == c.owner.ID && gjson.GetBytes(raw.Body, "previous_response_id").String() == c.previous {
		if attempt := shared.GetResponsesAttempt(ctx); attempt != nil && originMatches(c.owner.Origin, attempt.Origin()) &&
			c.owner.Origin.Generation != 0 && c.owner.Origin.Generation == attempt.Origin().Generation && c.lane.CanContinue(*c.owner) {
			policy.HTTPReason = ""
			_, policy.HandshakeTimeout = service.WebSocketDecision(key, legacyHandshake)
			return nil
		}
	}
	if !httpClient && mode != objects.ResponsesTransportWSOnly {
		policy.HTTPReason, policy.HandshakeTimeout = service.WebSocketTrafficDecision(key, legacyHandshake)
	}
	return nil
}

func resolveResponsesWSLargeHistoryMode(ctx context.Context, state *PersistenceState, outboundHeaders http.Header) httpclient.ResponsesWSLargeHistoryMode {
	if state == nil || state.RequestService == nil || state.RequestService.PayloadService == nil {
		return httpclient.ResponsesWSLargeHistoryOff
	}
	mode, percent := state.RequestService.PayloadService.ResponsesWSLargeHistory()
	switch mode {
	case "shadow":
		return httpclient.ResponsesWSLargeHistoryShadow
	case "trial":
		if percent <= 0 {
			return httpclient.ResponsesWSLargeHistoryOff
		}
		// Match WS connection pooling's final outbound Session_id header priority
		// (including channel header overrides) so the same physical WS connection
		// never diverges between image-deferral and prefix rollout buckets; fall back
		// to inbound Session_id, client session header, or trace thread/trace ID,
		// and never use gateway-generated per-turn shared.GetSessionID ("responses-<uuid>").
		var sessionKey string
		if outboundHeaders != nil {
			sessionKey = strings.TrimSpace(outboundHeaders.Get("Session_id"))
		}
		if sessionKey == "" && state.RawRequest != nil && state.RawRequest.Headers != nil {
			sessionKey = strings.TrimSpace(state.RawRequest.Headers.Get("Session_id"))
		}
		if sessionKey == "" {
			sessionKey = strings.TrimSpace(clientsession.FromContext(ctx))
		}
		if sessionKey == "" {
			if trace, ok := contexts.GetTrace(ctx); ok && trace != nil {
				if trace.ThreadID != 0 {
					sessionKey = "thread/" + strconv.Itoa(trace.ThreadID)
				} else {
					sessionKey = strings.TrimSpace(trace.TraceID)
				}
			}
		}
		if sessionKey == "" {
			return httpclient.ResponsesWSLargeHistoryOff
		}
		if percent >= 100 {
			return httpclient.ResponsesWSLargeHistoryEnforce
		}
		scope, _ := shared.GetSessionScope(ctx)
		bucket := xxhash.Sum64String(scope + "\x00" + sessionKey) % 100
		if bucket < uint64(percent) {
			return httpclient.ResponsesWSLargeHistoryEnforce
		}
		return httpclient.ResponsesWSLargeHistoryOff
	default:
		return httpclient.ResponsesWSLargeHistoryOff
	}
}

func configureResponsesHTTPHeaders(ch *biz.Channel, policy *httpclient.ResponsesWebSocketPolicy) {
	if target, ok := ch.Outbounds[string(llm.APIFormatOpenAIResponse)].(interface {
		PrepareResponsesHTTP(*httpclient.Request) *httpclient.Request
	}); ok {
		policy.PrepareHTTP = target.PrepareResponsesHTTP
	}
}

// Checkout has not written a frame. Keep the restored WS attempt even if HTTP
// cannot carry it; only the transport's handshake failure gate may switch it.
func (p *PersistentOutboundTransformer) restoreWebSocketContinuation(ctx context.Context, raw *httpclient.Request) error {
	if err := p.restoreNativeContinuation(ctx, raw); err != nil {
		return err
	}
	return p.configureRestoredFallback(raw, p.state.ResponsesContinuation.owner.Origin)
}

func (p *PersistentOutboundTransformer) configureRestoredFallback(raw *httpclient.Request, owner shared.ResponsesOrigin) error {
	policy := raw.ResponsesWebSocket
	if policy.HTTPDisabled {
		return nil
	}
	ch := p.GetCurrentChannel()
	entry := p.state.CurrentCandidate.Models[p.state.CurrentModelIndex]
	entries := []biz.ChannelModelEntry{entry}
	if forced := biz.ForcedAPIFormatsForCandidate(ch, entries, p.GetRequestedModel()); len(forced) != 0 {
		if !slices.Contains(forced, string(llm.APIFormatOpenAIResponseWebSocket)) || !slices.Contains(forced, string(llm.APIFormatOpenAIResponse)) {
			return nil
		}
	} else if !ch.WebSocketHTTPAllowed(entries, p.GetRequestedModel()) {
		return nil
	}
	if owner.ChannelID != ch.ID || owner.Endpoint != raw.URL || owner.Auth == "" ||
		owner.Model != gjson.GetBytes(raw.Body, "model").String() {
		return nil
	}
	req := &llm.Request{Model: owner.Model, APIFormat: llm.APIFormatOpenAIResponse, ResponsesMedia: p.media}
	if channelProtocolRejection(ch, req, llm.APIFormatOpenAIResponse) != "" {
		return nil
	}
	httpURL := p.responsesHTTPURL()
	if httpURL == "" {
		return nil
	}
	configureResponsesHTTPHeaders(ch, policy)
	policy.HTTPURL = httpURL
	target := responses.PrepareHTTPDispatchRequest(raw, false)
	// A route digest deliberately omits URL credentials and query parameters.
	// For a recovered native turn require the exact endpoint, including both.
	endpoint := owner.Endpoint
	if strings.HasPrefix(endpoint, "ws://") || strings.HasPrefix(endpoint, "wss://") {
		endpoint = "http" + endpoint[2:]
	}
	if target.URL != endpoint || responses.ContinuationAuthIdentity(target) != owner.Auth {
		policy.HTTPURL = ""
		return nil
	}
	policy.NativeOnly = false
	return nil
}

// Inspect the actual restored input only when the two transports lead to different origins.
func containsOpaqueResponsesInput(body []byte) bool {
	found := false
	gjson.GetBytes(body, "input").ForEach(func(_, item gjson.Result) bool {
		found = item.Get("encrypted_content").String() != ""
		if !found && item.Get("content").IsArray() {
			item.Get("content").ForEach(func(_, part gjson.Result) bool { found = part.Get("encrypted_content").String() != ""; return !found })
		}
		return !found
	})
	return found
}

func (p *PersistentOutboundTransformer) responsesHTTPURL() string {
	ch := p.GetCurrentChannel()
	format := string(llm.APIFormatOpenAIResponse)
	out, ok := ch.Outbounds[format].(interface{ ResponsesURL() string })
	if !ok {
		return ""
	}
	endpoint := out.ResponsesURL()
	addresses := ch.EnabledUpstreamAddresses(format)
	if p.addressIndex >= len(addresses) {
		return endpoint
	}
	base, err := url.Parse(ch.NormalizeUpstreamAddress(ch.BaseURL, format))
	if err != nil {
		return endpoint
	}
	resolved, err := url.Parse(endpoint)
	if err != nil || resolved.Host != base.Host {
		return endpoint
	}
	prefix := strings.TrimRight(base.Path, "/")
	if resolved.Path != prefix && !strings.HasPrefix(resolved.Path, prefix+"/") {
		return endpoint
	}
	address := addresses[p.addressIndex].URL
	if p.continuationAddresses != nil && p.addressIndex < len(p.continuationAddresses) {
		for _, a := range addresses {
			if a.URL == p.continuationAddresses[p.addressIndex].URL {
				address = a.URL
				break
			}
		}
	}
	selected, err := url.Parse(ch.NormalizeUpstreamAddress(address, format))
	if err != nil {
		return endpoint
	}
	resolved.Scheme, resolved.Host = selected.Scheme, selected.Host
	resolved.Path = strings.TrimRight(selected.Path, "/") + strings.TrimPrefix(resolved.Path, prefix)
	resolved.RawPath = ""
	return resolved.String()
}
