package biz

import (
	"slices"
	"strings"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// CodexVideoReadEligible 仅检查渠道配置。全局停用和渠道开关由调用方按当前策略判断。
func (c *Channel) CodexVideoReadEligible() bool {
	if c.Channel == nil || c.Type != channel.TypeCodex || !c.Credentials.IsOAuth() {
		return false
	}
	direct := func(url string) bool {
		base := strings.TrimSuffix(strings.TrimSuffix(url, "#"), "/")
		return base == "" || base == "https://chatgpt.com/backend-api/codex"
	}
	if !direct(c.BaseURL) {
		return false
	}
	if cfg := c.Settings; cfg != nil {
		if cfg.ResponsesTransportMode == objects.ResponsesTransportWSOnly || slices.Contains(cfg.DisabledEndpoints, string(llm.APIFormatOpenAIResponse)) {
			return false
		}
		if cfg.Proxy != nil && cfg.Proxy.Type == httpclient.ProxyTypeURL {
			return false
		}
		if len(cfg.UpstreamAddresses) > 0 || len(cfg.HeaderOverrideOperations) > 0 || len(cfg.OverrideHeaders) > 0 {
			return false
		}
	}
	if len(c.Endpoints) == 0 {
		return true
	}
	for _, ep := range NormalizeEndpoints(c.Endpoints, c.BaseURL) {
		if ep.APIFormat == string(llm.APIFormatOpenAIResponse) && (!direct(ep.BaseURL) || ep.Path != "" && ep.Path != "/responses") {
			return false
		}
	}
	return slices.ContainsFunc(c.DefaultEndpoints(), func(ep objects.ChannelEndpoint) bool { return ep.APIFormat == string(llm.APIFormatOpenAIResponse) })
}

func isResponsesEndpoint(format string) bool {
	return format == llm.APIFormatOpenAIResponse.String() || format == llm.APIFormatOpenAIResponseWebSocket.String()
}

// NormalizeEndpoints returns canonical copies; it never changes persisted input.
// Legacy explicit transport takes precedence over the inherited Base URL scheme.
func NormalizeEndpoints(endpoints []objects.ChannelEndpoint, baseURL string) []objects.ChannelEndpoint {
	normalized := make([]objects.ChannelEndpoint, 0, len(endpoints)+1)
	for _, ep := range endpoints {
		if !isResponsesEndpoint(ep.APIFormat) {
			normalized = append(normalized, ep)
			continue
		}
		resolvedBase := ep.BaseURL
		if resolvedBase == "" {
			resolvedBase = baseURL
		}
		// 已发布的 supports_websockets 表示附加能力；true 不能把 HTTP 入口移除。
		if ep.APIFormat == llm.APIFormatOpenAIResponse.String() && ep.SupportsWebSockets != nil {
			enabled := *ep.SupportsWebSockets
			ep.SupportsWebSockets = nil
			ep.Transport = ""
			base := strings.TrimSpace(resolvedBase)
			if strings.HasPrefix(strings.ToLower(base), "wss://") {
				ep.BaseURL = "https://" + base[len("wss://"):]
			} else if strings.HasPrefix(strings.ToLower(base), "ws://") {
				ep.BaseURL = "http://" + base[len("ws://"):]
			}
			normalized = append(normalized, ep)
			if enabled && !slices.ContainsFunc(endpoints, func(other objects.ChannelEndpoint) bool {
				return other.APIFormat == llm.APIFormatOpenAIResponseWebSocket.String()
			}) {
				ep.APIFormat = llm.APIFormatOpenAIResponseWebSocket.String()
				normalized = append(normalized, ep)
			}
			continue
		}
		if ep.APIFormat == llm.APIFormatOpenAIResponse.String() {
			legacy := ep
			legacy.BaseURL = resolvedBase
			if endpointTransport(legacy) == objects.ChannelEndpointTransportWebSocket {
				ep.APIFormat = llm.APIFormatOpenAIResponseWebSocket.String()
			} else if ep.Transport == objects.ChannelEndpointTransportHTTP {
				// Keep explicit HTTP authoritative after omitting the legacy field.
				base := strings.TrimSpace(resolvedBase)
				switch {
				case strings.HasPrefix(strings.ToLower(base), "wss://"):
					ep.BaseURL = "https://" + base[len("wss://"):]
				case strings.HasPrefix(strings.ToLower(base), "ws://"):
					ep.BaseURL = "http://" + base[len("ws://"):]
				}
			}
		}
		ep.Transport = ""
		normalized = append(normalized, ep)
	}
	return normalized
}

// DefaultEndpoints applies stored Responses-family intent before the normal merge.
// Codex's family entries are authoritative; other providers retain their defaults.
func (c *Channel) DefaultEndpoints() []objects.ChannelEndpoint {
	if c.Channel == nil {
		return nil
	}
	defaults := slices.Clone(DefaultEndpointsForChannelType(c.Type))
	if c.Type != channel.TypeCodex {
		for i, ep := range defaults {
			if ep.APIFormat == llm.APIFormatOpenAIResponse.String() {
				defaults[i].APIFormat = legacyResponsesFormat(c.Channel)
			}
		}
		return defaults
	}
	allowed := make(map[string]bool)
	for _, ep := range NormalizeEndpoints(c.Endpoints, c.BaseURL) {
		if isResponsesEndpoint(ep.APIFormat) {
			allowed[ep.APIFormat] = true
		}
	}
	if len(allowed) == 0 {
		allowed[llm.APIFormatOpenAIResponseWebSocket.String()] = true
		allowed[llm.APIFormatOpenAIResponse.String()] = endpointTransport(objects.ChannelEndpoint{BaseURL: c.BaseURL}) != objects.ChannelEndpointTransportWebSocket
	}
	return slices.DeleteFunc(defaults, func(ep objects.ChannelEndpoint) bool {
		return isResponsesEndpoint(ep.APIFormat) && !allowed[ep.APIFormat]
	})
}

func legacyResponsesFormat(c *ent.Channel) string {
	for _, ep := range c.Endpoints {
		if ep.APIFormat == llm.APIFormatOpenAIResponse.String() {
			return NormalizeEndpoints([]objects.ChannelEndpoint{ep}, c.BaseURL)[0].APIFormat
		}
	}
	for _, ep := range c.Endpoints {
		if ep.APIFormat == llm.APIFormatOpenAIResponseWebSocket.String() {
			return llm.APIFormatOpenAIResponse.String()
		}
	}
	return NormalizeEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String()}}, c.BaseURL)[0].APIFormat
}

func normalizeModelProtocols(settings *objects.ChannelSettings, source *ent.Channel) *objects.ChannelSettings {
	if settings == nil || len(settings.ModelProtocols) == 0 || legacyResponsesFormat(source) != llm.APIFormatOpenAIResponseWebSocket.String() {
		return settings
	}
	copy := *settings
	copy.ModelProtocols = slices.Clone(settings.ModelProtocols)
	for i, mp := range copy.ModelProtocols {
		copy.ModelProtocols[i].APIFormats = slices.Clone(mp.APIFormats)
		for j, format := range mp.APIFormats {
			if format == llm.APIFormatOpenAIResponse.String() {
				copy.ModelProtocols[i].APIFormats[j] = llm.APIFormatOpenAIResponseWebSocket.String()
			}
		}
	}
	return &copy
}
