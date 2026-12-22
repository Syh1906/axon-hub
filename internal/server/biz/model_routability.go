package biz

import (
	"context"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
)

// hasCapableEndpointForModel reports whether any structurally matched channel
// exposes an endpoint that can serve the configured model type.
//
// This is a list-time capability check. It intentionally ignores request-specific
// When conditions, stream policy, and quota so /v1/models stays stable.
func hasCapableEndpointForModel(ctx context.Context, m *ent.Model, targetID string, connections []*ModelChannelConnection) bool {
	if m == nil || len(connections) == 0 {
		return false
	}

	requestType := llm.RequestTypeForModelType(m.Type.String())
	allowed := llm.CapableAPIFormats(requestType)
	if len(allowed) == 0 {
		// Unknown model types keep the existing association-only visibility.
		return true
	}

	supports := func(endpoints []objects.ChannelEndpoint) bool {
		for _, ep := range endpoints {
			if _, ok := allowed[ep.APIFormat]; ok {
				return true
			}
		}
		// 没有专用图片接口时，选路会使用首个接口。Gemini 的 generateContent 可在这条路径上生图。
		return requestType == llm.RequestTypeImage && len(endpoints) > 0 && endpoints[0].APIFormat == llm.APIFormatGeminiContents.String()
	}

	for _, conn := range connections {
		if conn == nil || conn.Channel == nil {
			continue
		}

		if requestType != llm.RequestTypeImage {
			if supports(mergeEndpoints(DefaultEndpointsForChannelType(conn.Channel.Type), conn.Channel.Endpoints)) {
				return true
			}
			continue
		}

		ch := &Channel{Channel: conn.Channel}
		endpoints := ch.ResolveEndpoints()
		if len(conn.Models) == 0 || ch.Settings == nil || len(ch.Settings.ModelProtocols) == 0 {
			if supports(endpoints) {
				return true
			}
			continue
		}
		for _, entry := range conn.Models {
			if supports(ApplyForcedAPIFormats(ctx, ch, []ChannelModelEntry{entry}, targetID, endpoints)) {
				return true
			}
		}
	}

	return false
}
