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

type discoveryProtocol struct {
	format   llm.APIFormat
	protocol string
	endpoint string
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

func (out *ModelDiscoveryFields) addProtocol(spec discoveryProtocol, routes []*orchestrator.ProtocolRoute) {
	var conditions []objects.Condition
	conditional := false
	for _, route := range routes {
		switch route.State {
		case "native", "converted":
			out.SupportedProtocols = append(out.SupportedProtocols, spec.protocol)
			out.SupportedEndpoints = append(out.SupportedEndpoints, spec.endpoint)
			return
		case "conditional":
			conditional = true
			if publicProtocolCondition(route.Condition) {
				conditions = append(conditions, *route.Condition)
			}
		}
	}
	if conditional {
		out.ConditionalProtocols = append(out.ConditionalProtocols, spec.protocol)
		if len(conditions) > 0 {
			if out.ProtocolConditions == nil {
				out.ProtocolConditions = make(map[string][]objects.Condition)
			}
			out.ProtocolConditions[spec.protocol] = conditions
		}
	}
}

func openAIModelDiscovery(ctx context.Context, m biz.ModelFacade, selection openAIModelSelection) ModelDiscoveryFields {
	var out ModelDiscoveryFields
	wantInput := selection.includes("input_modalities")
	wantReasoning := selection.includes("reasoning")
	wantLevels := selection.includes("supported_reasoning_levels")
	wantFields := wantInput || wantReasoning || wantLevels
	var eligible discoveryRoutes
	// Probing chat endpoints cannot establish support for other model types.
	if m.ConfiguredModel.Type == model.TypeChat {
		wantProtocols := selection.includes("protocols")
		if !wantFields && !wantProtocols {
			return out
		}
		matches := m.DiscoveryMatches()
		var channels map[int]*ent.Channel
		if wantFields {
			eligible, channels = newDiscoveryRoutes(m)
		}
		for _, spec := range []discoveryProtocol{
			{llm.APIFormatOpenAIChatCompletion, "chat_completions", "/v1/chat/completions"},
			{llm.APIFormatOpenAIResponse, "responses", "/v1/responses"},
			{llm.APIFormatAnthropicMessage, "messages", "/v1/messages"},
			{llm.APIFormatGeminiContents, "gemini", "/v1beta/models"},
		} {
			openAI := spec.format == llm.APIFormatOpenAIChatCompletion || spec.format == llm.APIFormatOpenAIResponse
			collect := wantFields && (selection.catalog || openAI)
			if !wantProtocols && !collect {
				continue
			}
			routes := orchestrator.InspectMatchedProtocolRoutes(ctx, m.TargetID, spec.format, matches)
			if wantProtocols {
				out.addProtocol(spec, routes)
			}
			if collect {
				eligible.add(routes, channels)
			}
		}
		if len(eligible.channels) == 0 {
			return out
		}
	}
	card := m.ConfiguredModel.ModelCard
	if wantInput {
		out.InputModalities = card.Modalities.Input
	}
	if wantReasoning {
		out.Reasoning = declaredReasoning(card)
	}
	if wantLevels {
		out.SupportedReasoningLevels = eligible.reasoningLevels(card)
	}
	return out
}

func declaredReasoning(card *objects.ModelCard) *bool {
	if card.Reasoning.Supported || card.Reasoning.SupportDeclared {
		return &card.Reasoning.Supported
	}
	return nil
}

func (r discoveryRoutes) fields(card *objects.ModelCard) ModelDiscoveryFields {
	return ModelDiscoveryFields{
		ContextLength:            card.Limit.Context,
		MaxOutputTokens:          card.Limit.Output,
		InputModalities:          card.Modalities.Input,
		Reasoning:                declaredReasoning(card),
		SupportedReasoningLevels: r.reasoningLevels(card),
	}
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

func newDiscoveryRoutes(m biz.ModelFacade) (discoveryRoutes, map[int]*ent.Channel) {
	channels := make(map[int]*ent.Channel, len(m.Connections))
	for _, conn := range m.Connections {
		channels[conn.Channel.ID] = conn.Channel
	}
	return discoveryRoutes{nativeMessages: true, forwardsEffort: true}, channels
}

func (r *discoveryRoutes) add(routes []*orchestrator.ProtocolRoute, channels map[int]*ent.Channel) {
	for _, route := range routes {
		if route.State == "excluded" {
			continue
		}
		// Effort mappings belong to the channel, but retry models can use different outbounds.
		if ch := channels[route.ChannelID]; ch != nil {
			r.channels = append(r.channels, ch)
			delete(channels, route.ChannelID)
		}
		r.nativeMessages = r.nativeMessages && route.APIFormat == llm.APIFormatAnthropicMessage.String()
		// The Ollama chat outbound has no request option for reasoning effort.
		r.forwardsEffort = r.forwardsEffort && route.APIFormat != llm.APIFormatOllamaChat.String()
	}
}

func modelDiscoveryRoutes(ctx context.Context, m biz.ModelFacade, formats ...llm.APIFormat) discoveryRoutes {
	result, channels := newDiscoveryRoutes(m)
	matches := m.DiscoveryMatches()
	for _, format := range formats {
		result.add(orchestrator.InspectMatchedProtocolRoutes(ctx, m.TargetID, format, matches), channels)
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
