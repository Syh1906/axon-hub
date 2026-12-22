package biz

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
)

func TestHasCapableEndpointForModel(t *testing.T) {
	t.Parallel()

	chatModel := &ent.Model{Type: model.TypeChat}
	embeddingModel := &ent.Model{Type: model.TypeEmbedding}

	openaiChannel := &ent.Channel{Type: channel.TypeOpenai}
	responsesOnlyChannel := &ent.Channel{
		Type:      channel.TypeOpenaiResponses,
		Endpoints: []objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String()}},
	}
	embeddingOnlyChannel := &ent.Channel{
		Type:      channel.TypeOpenai,
		Endpoints: []objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIEmbedding.String()}},
	}

	require.False(t, hasCapableEndpointForModel(t.Context(), nil, "", []*ModelChannelConnection{{Channel: openaiChannel}}))
	require.False(t, hasCapableEndpointForModel(t.Context(), chatModel, "chat", nil))
	require.True(t, hasCapableEndpointForModel(t.Context(), chatModel, "chat", []*ModelChannelConnection{{Channel: openaiChannel}}))
	require.True(t, hasCapableEndpointForModel(t.Context(), chatModel, "chat", []*ModelChannelConnection{{Channel: responsesOnlyChannel}}))
	require.False(t, hasCapableEndpointForModel(t.Context(), embeddingModel, "embedding", []*ModelChannelConnection{{Channel: responsesOnlyChannel}}))
	require.True(t, hasCapableEndpointForModel(t.Context(), embeddingModel, "embedding", []*ModelChannelConnection{{Channel: embeddingOnlyChannel}}))
	require.True(t, hasCapableEndpointForModel(t.Context(), chatModel, "chat", []*ModelChannelConnection{
		{Channel: embeddingOnlyChannel},
		{Channel: openaiChannel},
	}))
}

func TestGeminiImageModelVisibility(t *testing.T) {
	t.Parallel()

	imageModel := &ent.Model{Type: model.TypeImageGeneration}
	visible := func(ch *ent.Channel) bool {
		return hasCapableEndpointForModel(t.Context(), imageModel, "public-image", []*ModelChannelConnection{{
			Channel: ch,
			Models:  []ChannelModelEntry{{ActualModel: "upstream-image"}},
		}})
	}
	require.False(t, visible(&ent.Channel{Type: channel.TypeOpenaiResponses}))
	require.True(t, visible(&ent.Channel{Type: channel.TypeOpenai}))
	gemini := &ent.Channel{Type: channel.TypeGemini}
	require.True(t, visible(gemini))
	gemini.Settings = &objects.ChannelSettings{DisabledEndpoints: []string{llm.APIFormatGeminiContents.String()}}
	require.False(t, visible(gemini))
	gemini.Settings = &objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{
		Model: "public-image", APIFormats: []string{llm.APIFormatGeminiEmbedding.String()},
	}}}
	require.False(t, visible(gemini))

	mixed := &ent.Channel{Type: channel.TypeOpenaiResponses, Endpoints: []objects.ChannelEndpoint{{APIFormat: llm.APIFormatGeminiContents.String()}}}
	require.False(t, visible(mixed))
	mixed.Settings = &objects.ChannelSettings{ModelProtocols: []objects.ModelProtocol{{
		Model: "upstream-image", APIFormats: []string{llm.APIFormatGeminiContents.String()},
	}}}
	require.True(t, visible(mixed))
}
