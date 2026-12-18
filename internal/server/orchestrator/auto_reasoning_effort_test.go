package orchestrator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

func TestSplitAutoReasoningEffortModel(t *testing.T) {
	tests := []struct {
		name           string
		model          string
		wantBaseModel  string
		wantEffort     string
		wantNormalized bool
	}{
		{
			name:           "supports xhigh",
			model:          "gpt-5.4-xhigh",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "xhigh",
			wantNormalized: true,
		},
		{
			name:           "supports max",
			model:          "gpt-5.4-max",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "max",
			wantNormalized: true,
		},
		{
			name:           "ignores qwen max model",
			model:          "qwen3.7-max",
			wantNormalized: false,
		},
		{
			name:           "ignores namespaced qwen max model",
			model:          "qwen/qwen3-max",
			wantNormalized: false,
		},
		{
			name:           "supports uppercase suffix",
			model:          "gpt-5.4-HIGH",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "high",
			wantNormalized: true,
		},
		{
			name:           "ignores unsupported suffix",
			model:          "gpt-5.4-ultra",
			wantNormalized: false,
		},
		{
			name:           "ignores missing base model",
			model:          "-high",
			wantNormalized: false,
		},
		{
			name:           "ignores model without suffix",
			model:          "gpt-5.4",
			wantNormalized: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseModel, effort, ok := splitAutoReasoningEffortModel(tt.model)
			assert.Equal(t, tt.wantNormalized, ok)
			assert.Equal(t, tt.wantBaseModel, baseModel)
			assert.Equal(t, tt.wantEffort, effort)
		})
	}
}

func TestPersistentReasoningSkipsAutoEffort(t *testing.T) {
	m := autoReasoningEffortMiddleware{settings: &RequestSettings{ModelSettings: biz.SystemModelSettings{AutoReasoningEffort: true}}}
	raw := &httpclient.Request{Body: []byte(`{"model":"gpt-6.3-astra-high","tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":"go"}`)}
	req, err := responses.NewInboundTransformer().TransformRequest(t.Context(), raw)
	require.NoError(t, err)
	got, err := m.OnInboundLlmRequest(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "gpt-6.3-astra", got.Model)
	require.Empty(t, got.ReasoningEffort)
}

func TestResponsesReasoningFinalOverrides(t *testing.T) {
	for _, tc := range []struct {
		body       string
		persistent bool
		field      string
	}{
		{`{"model":"gpt-6.3-astra","reasoning":{"effort":"max"}}`, false, ""},
		{`{"model":"gpt-6.3-astra","temperature":0.2}`, false, "temperature"},
		{`{"model":"gpt-6.3-astra","top_p":0.5}`, false, "top_p"},
		{`{"model":"gpt-6.3-astra","include":["message.output_text.logprobs"]}`, false, "logprobs"},
		{`{"model":"gpt-6.2-sol","temperature":0.2}`, false, ""},
		{`{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"}}`, false, "effort"},
		{`{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent"}}`, false, "effort"},
		{`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"effort":"minimal"}}]}`, false, "effort"},
		{`{"model":"gpt-6.3-astra-2026-12-10","service_tier":"ultrafast"}`, false, "service_tier"},
		{`{"model":"gpt-6.2-sol","reasoning":{"effort":"none"}}`, false, ""},
		{`{"model":"gpt-6.2-sol","tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`, false, "persistent"},
		{`{"model":"gpt-6.2-astra","tools":[{"type":"clock"}],"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}]}`, false, "persistent"},
		{`{"model":"gpt-6.2-sol","input":"persistent","tools":[{"type":"function","name":"persistent"}]}`, false, ""},
		{`{"model":"gpt-6.3-astra","tools":[{"type":"clock"}]}`, true, "persistent"},
		{`{"model":"gpt-6.3-astra","input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}]}`, false, "clock"},
		{`{"model":"gpt-6.3-astra","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`, true, "clock"},
	} {
		p := &PersistentOutboundTransformer{persistentReasoning: tc.persistent}
		_, err := validateResponsesReasoning(p).OnOutboundRawRequest(t.Context(), &httpclient.Request{Body: []byte(tc.body), APIFormat: string(llm.APIFormatOpenAIResponse)})
		if tc.field == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, tc.field)
		}
	}
}

func TestRecoveredReasoningPreservesModelSuffix(t *testing.T) {
	m := autoReasoningEffortMiddleware{settings: &RequestSettings{ModelSettings: biz.SystemModelSettings{AutoReasoningEffort: true}}}
	req, err := m.OnInboundLlmRequest(t.Context(), &llm.Request{Model: "gpt-xhigh", ReasoningEffort: "high"})
	require.NoError(t, err)
	restored := &llm.Request{ReasoningEffort: "max"}
	applyRecoveredReasoning(req, restored)
	require.Equal(t, "xhigh", req.ReasoningEffort)
	ordinary := &llm.Request{ReasoningBudget: new(int64(2048))}
	applyRecoveredReasoning(ordinary, restored)
	require.Equal(t, "max", ordinary.ReasoningEffort)
	require.Nil(t, ordinary.ReasoningBudget)
}

func TestAutoReasoningEffortMiddleware_OnInboundLlmRequest(t *testing.T) {
	tests := []struct {
		name       string
		settings   biz.SystemModelSettings
		request    *llm.Request
		wantModel  string
		wantEffort string
	}{
		{
			name: "disabled setting leaves request unchanged",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: false,
			},
			request: &llm.Request{
				Model: "gpt-5.4-xhigh",
			},
			wantModel:  "gpt-5.4-xhigh",
			wantEffort: "",
		},
		{
			name: "enabled setting applies xhigh suffix",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			request: &llm.Request{
				Model: "gpt-5.4-xhigh",
			},
			wantModel:  "gpt-5.4",
			wantEffort: "xhigh",
		},
		{
			name: "enabled setting applies max suffix",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			request: &llm.Request{
				Model: "gpt-5.4-max",
			},
			wantModel:  "gpt-5.4",
			wantEffort: "max",
		},
		{
			name: "enabled setting keeps qwen max model unchanged",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			request: &llm.Request{
				Model: "qwen3.7-max",
			},
			wantModel:  "qwen3.7-max",
			wantEffort: "",
		},
		{
			name: "suffix reasoning effort overrides explicit request value",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			request: &llm.Request{
				Model:           "gpt-5.4-xhigh",
				ReasoningEffort: "high",
			},
			wantModel:  "gpt-5.4",
			wantEffort: "xhigh",
		},
		{
			name: "unsupported suffix is ignored",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			request: &llm.Request{
				Model: "gpt-5.4-ultra",
			},
			wantModel:  "gpt-5.4-ultra",
			wantEffort: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			middleware := applyAutoReasoningEffort(&RequestSettings{ModelSettings: tt.settings})
			result, err := middleware.OnInboundLlmRequest(context.Background(), tt.request)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantModel, result.Model)
			assert.Equal(t, tt.wantEffort, result.ReasoningEffort)
		})
	}
}
