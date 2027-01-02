package orchestrator

import (
	"context"
	"errors"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

var errResponsesHistoryRejected = errors.New("restored Responses history failed validation")

func (c *responsesContinuation) transfer() *objects.ResponsesTransfer {
	t := &objects.ResponsesTransfer{ClientMode: c.clientMode}
	if c.clientBytes > 0 {
		t.ClientBytes = new(c.clientBytes)
	}
	if n := c.capture.restoredBytes; n > 0 {
		t.RestoredBytes, t.History = new(n), "restored"
		if c.adaptiveFull {
			t.History = "adaptive_full"
		}
	} else if c.lane != nil && !c.retain && !c.lane.CacheEnabled() {
		t.History = "disabled"
	}
	return t
}

func recordResponsesUpload(selection *objects.RequestExecutionSelection, size, compressed int, wsMode string) {
	t := *selection.Transfer
	t.UpstreamBytes = new(size)
	if compressed > 0 {
		t.CompressedBytes = new(compressed)
	}
	if wsMode != "" {
		// Socket checkout can turn an HTTP full input into a prefix-matched
		// delta, or replace a stale native delta with a restored full frame.
		selection.UpstreamTransport, t.UpstreamMode = responses.TransportWebSocket, wsMode
	} else {
		selection.UpstreamTransport, t.UpstreamMode = responses.TransportHTTP, "full"
		if t.ClientMode == "delta" && t.RestoredBytes == nil {
			t.UpstreamMode = "delta"
		}
	}
	if t.UpstreamMode == "delta" && t.RestoredBytes == nil && t.History != "upstream_missing" {
		t.History = "native"
	}
	selection.Transfer = &t
}

// A completed handshake and a prefix decision precede even a local frame-size
// refusal. Neither is evidence that the application payload was sent.
func observeWebSocketCache(selection *objects.RequestExecutionSelection, trace *httpclient.TransportTrace, sent bool) {
	if selection.Cache == nil || selection.UpstreamTransport != responses.TransportWebSocket {
		return
	}
	ws := trace.Snapshot().WebSocket
	if ws == nil {
		return
	}
	evidence := *selection.Cache
	evidence.Handshake = ws.SessionTag
	evidence.Connection, evidence.Reason, evidence.PoolMiss = ws.Connection, ws.Reason, ws.PoolMiss
	evidence.MismatchAt, evidence.MismatchDetail, evidence.MismatchIndex = ws.MismatchAt, ws.MismatchDetail, ws.MismatchIndex
	if sent && ws.FrameBytes > 0 {
		evidence.OutboundKey, evidence.Tools = ws.CacheKeyTag, ws.ToolsTag
	}
	selection.Cache = &evidence
}

func observeResponsesUpload(ctx context.Context, selection *objects.RequestExecutionSelection, req *httpclient.Request, trackTier bool) {
	trace := req.TransportTrace
	size, compressed, wsMode, sent := trace.UploadedPayload()
	if trackTier {
		selection.OutboundTierSent = new(sent)
	}
	if selection.Transfer == nil {
		return
	}
	if sent && size > 0 {
		recordResponsesUpload(selection, size, compressed, wsMode)
	}
	if selection.UpstreamTransport == responses.TransportWebSocket {
		observeWebSocketCache(selection, trace, sent)
		return
	}
	if !sent {
		if _, headers := trace.ResponseTimes(); headers == nil {
			return
		}
	}
	cache := selection.Cache
	if cache != nil {
		evidence := *cache
		evidence.OutboundKey, evidence.Tools = responses.HTTPResponseCacheTags(ctx, req.Body)
		cache = &evidence
	}
	if sent {
		selection.Cache = cache
		return
	}
	// HTTP/2 can deliver response headers while the body is still being
	// uploaded. Keep only this attempt's trace, never the request or body.
	selection.UpstreamTransport = responses.TransportHTTP
	selection.DeferUpload(func(final *objects.RequestExecutionSelection) bool {
		n, encoded, mode, completed := trace.UploadedPayload()
		if !completed || n <= 0 {
			return false
		}
		recordResponsesUpload(final, n, encoded, mode)
		final.Cache = cache
		if trackTier {
			final.OutboundTierSent = new(true)
		}
		return true
	})
}

func inboundCacheEvidence(ctx context.Context, key *string) *objects.ResponsesCacheEvidence {
	if biz.PeerDictionaryScope(ctx) == "" {
		return nil
	}
	evidence := &objects.ResponsesCacheEvidence{Scope: responses.CacheDiagnosticScope(ctx)}
	if key != nil {
		evidence.InboundKey = responses.CacheKeyTag(ctx, *key)
	}
	return evidence
}

func upstreamHistoryRejected(err error) bool {
	if errors.Is(err, shared.ErrResponsesContinuationUnavailable) {
		// A local checkout miss carries neither of the peer's delivery markers.
		return errors.Is(err, shared.ErrUpstreamContinuationRejected) || errors.Is(err, httpclient.ErrRequestMayHaveExecuted)
	}
	return shared.IsResponsesRecoveryError(err)
}

func responsesHistoryReason(ctx context.Context) string {
	if lane := shared.GetResponsesLane(ctx); lane != nil {
		id, _ := ctx.Value(responsesPreviousIDContextKey{}).(string)
		if reason := lane.HistoryReason(id); reason != "" {
			return reason
		}
	}
	return "missing"
}

func responsesHistoryFailure(ctx context.Context) string {
	const retry = " Resend the full input without previous_response_id."
	switch responsesHistoryReason(ctx) {
	case "capacity":
		return "The previous turn exceeded the available history cache capacity and was not saved." + retry
	case "expired":
		return "The cached conversation history expired after inactivity." + retry
	case "evicted":
		return "The conversation history was evicted from the cache to free memory." + retry
	case "disabled":
		return "Conversation history caching is disabled." + retry
	case "incomplete":
		return "The previous turn did not leave a complete conversation history." + retry
	default:
		return "No usable history was found for this previous_response_id." + retry
	}
}
