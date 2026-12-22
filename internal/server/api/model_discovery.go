package api

import (
	"context"
	"slices"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm"
)

type discoveryRoutes struct {
	channels       []*ent.Channel
	nativeMessages bool
	forwardsEffort bool
}

type ModelDiscoveryFields struct {
	ContextLength            int                            `json:"context_length,omitempty"`
	MaxOutputTokens          int                            `json:"max_output_tokens,omitempty"`
	InputModalities          []string                       `json:"input_modalities,omitempty"`
	Reasoning                *bool                          `json:"reasoning,omitempty"`
	SupportedReasoningLevels []string                       `json:"supported_reasoning_levels,omitempty"`
	SupportedProtocols       []string                       `json:"supported_protocols,omitempty"`
	SupportedEndpoints       []string                       `json:"supported_endpoints,omitempty"`
	ConditionalProtocols     []string                       `json:"conditional_protocols,omitempty"`
	ProtocolConditions       map[string][]objects.Condition `json:"protocol_conditions,omitempty"`
}

type deliverableProtocolSummary struct {
	Protocols            []string
	Endpoints            []string
	ConditionalProtocols []string
	ProtocolConditions   map[string][]objects.Condition
}

// Never publish channel routing headers or values in a public model listing.
// Keep each alternative intact: dropping one clause would relax its conditions.
func publicProtocolCondition(c *objects.Condition) bool {
	if c == nil {
		return false
	}
	if len(c.Conditions) > 0 {
		if c.Field != "" || c.Value != nil {
			return false
		}
		for i := range c.Conditions {
			if !publicProtocolCondition(&c.Conditions[i]) {
				return false
			}
		}
		return true
	}
	switch c.Field {
	case objects.ModelAssociationConditionFieldPromptTokens, objects.ModelAssociationConditionFieldStream,
		objects.ModelAssociationConditionFieldRequestFormat, objects.ModelAssociationConditionFieldReasoningEffort,
		objects.ModelAssociationConditionFieldDailyTime, objects.ModelAssociationConditionFieldHasImage,
		objects.ModelAssociationConditionFieldHasVideo, objects.ModelAssociationConditionFieldHasDocument,
		objects.ModelAssociationConditionFieldHasAudio:
		return true
	}
	return false
}

func modelDeliverableProtocols(ctx context.Context, m biz.ModelFacade) deliverableProtocolSummary {
	// InspectMatchedProtocolRoutes probes chat requests. Shared channel endpoints
	// do not establish chat support for embeddings, images or other model types.
	if m.ConfiguredModel.Type != model.TypeChat || m.ConfiguredModel.ModelCard == nil {
		return deliverableProtocolSummary{}
	}

	type probeSpec struct {
		format   llm.APIFormat
		protocol string
		endpoint string
	}
	specs := []probeSpec{
		{format: llm.APIFormatOpenAIChatCompletion, protocol: "chat_completions", endpoint: "/v1/chat/completions"},
		{format: llm.APIFormatOpenAIResponse, protocol: "responses", endpoint: "/v1/responses"},
		{format: llm.APIFormatAnthropicMessage, protocol: "messages", endpoint: "/v1/messages"},
		{format: llm.APIFormatGeminiContents, protocol: "gemini", endpoint: "/v1beta/models"},
	}
	matches := m.DiscoveryMatches()
	var out deliverableProtocolSummary
	for _, spec := range specs {
		routes := orchestrator.InspectMatchedProtocolRoutes(ctx, m.TargetID, spec.format, matches)
		hasUnconditional := false
		hasConditional := false
		var conditions []objects.Condition
		for _, route := range routes {
			switch route.State {
			case "native", "converted":
				hasUnconditional = true
			case "conditional":
				hasConditional = true
				if publicProtocolCondition(route.Condition) {
					conditions = append(conditions, *route.Condition)
				}
			}
		}
		if hasUnconditional {
			out.Protocols = append(out.Protocols, spec.protocol)
			out.Endpoints = append(out.Endpoints, spec.endpoint)
		} else if hasConditional {
			out.ConditionalProtocols = append(out.ConditionalProtocols, spec.protocol)
			if len(conditions) > 0 {
				if out.ProtocolConditions == nil {
					out.ProtocolConditions = make(map[string][]objects.Condition)
				}
				out.ProtocolConditions[spec.protocol] = conditions
			}
		}
	}
	return out
}

func (r discoveryRoutes) fields(card *objects.ModelCard) ModelDiscoveryFields {
	fields := ModelDiscoveryFields{
		ContextLength:            card.Limit.Context,
		MaxOutputTokens:          card.Limit.Output,
		InputModalities:          card.Modalities.Input,
		SupportedReasoningLevels: r.reasoningLevels(card),
	}
	if card.Reasoning.Supported || card.Reasoning.SupportDeclared {
		fields.Reasoning = &card.Reasoning.Supported
	}
	return fields
}

func modelDiscoveryFields(ctx context.Context, m biz.ModelFacade, formats ...llm.APIFormat) ModelDiscoveryFields {
	card := m.ConfiguredModel.ModelCard
	if card == nil {
		return ModelDiscoveryFields{}
	}
	var routes discoveryRoutes
	if m.ConfiguredModel.Type == model.TypeChat {
		routes = modelDiscoveryRoutes(ctx, m, formats...)
		if len(routes.channels) == 0 {
			return ModelDiscoveryFields{}
		}
	}
	return routes.fields(card)
}

func modelDiscoveryRoutes(ctx context.Context, m biz.ModelFacade, formats ...llm.APIFormat) discoveryRoutes {
	channels := make(map[int]*ent.Channel, len(m.Connections))
	for _, conn := range m.Connections {
		channels[conn.Channel.ID] = conn.Channel
	}
	result := discoveryRoutes{nativeMessages: true, forwardsEffort: true}
	matches := m.DiscoveryMatches()
	for _, format := range formats {
		for _, route := range orchestrator.InspectMatchedProtocolRoutes(ctx, m.TargetID, format, matches) {
			if route.State == "excluded" {
				continue
			}
			if ch := channels[route.ChannelID]; ch != nil {
				result.channels = append(result.channels, ch)
				delete(channels, route.ChannelID)
			}
			result.nativeMessages = result.nativeMessages && route.APIFormat == llm.APIFormatAnthropicMessage.String()
			// The Ollama chat outbound has no request option for reasoning effort.
			result.forwardsEffort = result.forwardsEffort && route.APIFormat != llm.APIFormatOllamaChat.String()
		}
	}
	return result
}

func (r discoveryRoutes) acceptsMappedEffort(level string, accepted []string) bool {
	if len(r.channels) == 0 || !r.forwardsEffort {
		return false
	}
	for _, ch := range r.channels {
		mapped := level
		if ch.Settings != nil {
			mapped = llm.ApplyReasoningEffortMapping(level, ch.Settings.TransformOptions.ReasoningEffortMapping)
		}
		if !slices.Contains(accepted, mapped) {
			return false
		}
	}
	return true
}

func (r discoveryRoutes) reasoningLevels(card *objects.ModelCard) []string {
	if !card.Reasoning.Supported {
		return nil
	}
	var levels []string
	for _, level := range card.ReasoningEfforts {
		if level != "" && r.acceptsMappedEffort(level, card.ReasoningEfforts) && !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	return levels
}
