package llm

import "encoding/json"

// ProviderExtensions carries provider/API-format private data that should not
// be serialized through the common llm request/response JSON model.
type ProviderExtensions struct {
	OpenAIResponses *OpenAIResponsesProviderExtensions `json:"-"`
}

type OpenAIResponsesProviderExtensions struct {
	Request *OpenAIResponsesRequestExtensions `json:"-"`
}

type OpenAIResponsesRequestExtensions struct {
	AdditionalWebSearch       bool            `json:"-"`
	AdditionalImageGeneration bool            `json:"-"`
	ReasoningContext          string          `json:"-"`
	ReasoningExperimental     json.RawMessage `json:"-"`
	PersistentReasoning       bool            `json:"-"`
	InitialEffort             string          `json:"-"`
	// EffortUpdate 是最后一次更改档位的原始片段下标加一，零表示沿用顶层设置。
	EffortUpdate   int                          `json:"-"`
	RawFields      map[string]json.RawMessage   `json:"-"`
	RawTools       []OpenAIResponsesRawFragment `json:"-"`
	ToolSignatures []string                     `json:"-"`
	RawToolChoice  json.RawMessage              `json:"-"`
	RawInputItems  []OpenAIResponsesRawFragment `json:"-"`
}

type OpenAIResponsesRawFragment struct {
	// InputIndex 是原始 input 的下标。OriginalIndex 是结构化转换后回填片段的位置。
	InputIndex    int    `json:"-"`
	Type          string `json:"-"`
	Name          string `json:"-"`
	CallID        string `json:"-"`
	OriginalIndex int    `json:"-"`
	// RepresentedToolCount is the number of structured tools replaced when Raw is replayed.
	RepresentedToolCount int             `json:"-"`
	Raw                  json.RawMessage `json:"-"`
}

func (req *Request) HasPersistentReasoning() bool {
	return req != nil && req.ProviderExtensions != nil && req.ProviderExtensions.OpenAIResponses != nil &&
		req.ProviderExtensions.OpenAIResponses.Request != nil && req.ProviderExtensions.OpenAIResponses.Request.PersistentReasoning
}

func EnsureOpenAIResponsesProviderExtensions(req *Request) *OpenAIResponsesProviderExtensions {
	if req == nil {
		return nil
	}

	if req.ProviderExtensions == nil {
		req.ProviderExtensions = &ProviderExtensions{}
	}

	if req.ProviderExtensions.OpenAIResponses == nil {
		req.ProviderExtensions.OpenAIResponses = &OpenAIResponsesProviderExtensions{}
	}

	return req.ProviderExtensions.OpenAIResponses
}

func CloneProviderExtensions(src *ProviderExtensions) *ProviderExtensions {
	if src == nil {
		return nil
	}

	cloned := &ProviderExtensions{}
	if src.OpenAIResponses != nil {
		cloned.OpenAIResponses = &OpenAIResponsesProviderExtensions{}
		if src.OpenAIResponses.Request != nil {
			cloned.OpenAIResponses.Request = &OpenAIResponsesRequestExtensions{
				AdditionalWebSearch:       src.OpenAIResponses.Request.AdditionalWebSearch,
				AdditionalImageGeneration: src.OpenAIResponses.Request.AdditionalImageGeneration,
				ReasoningContext:          src.OpenAIResponses.Request.ReasoningContext,
				ReasoningExperimental:     cloneRawMessage(src.OpenAIResponses.Request.ReasoningExperimental),
				PersistentReasoning:       src.OpenAIResponses.Request.PersistentReasoning,
				InitialEffort:             src.OpenAIResponses.Request.InitialEffort,
				EffortUpdate:              src.OpenAIResponses.Request.EffortUpdate,
				RawFields:                 cloneRawMessageMap(src.OpenAIResponses.Request.RawFields),
				RawTools:                  cloneOpenAIResponsesRawFragments(src.OpenAIResponses.Request.RawTools),
				ToolSignatures:            append([]string(nil), src.OpenAIResponses.Request.ToolSignatures...),
				RawToolChoice:             cloneRawMessage(src.OpenAIResponses.Request.RawToolChoice),
				RawInputItems:             cloneOpenAIResponsesRawFragments(src.OpenAIResponses.Request.RawInputItems),
			}
		}
	}

	return cloned
}

func cloneRawMessageMap(src map[string]json.RawMessage) map[string]json.RawMessage {
	if len(src) == 0 {
		return nil
	}

	out := make(map[string]json.RawMessage, len(src))
	for key, value := range src {
		out[key] = cloneRawMessage(value)
	}

	return out
}

func cloneOpenAIResponsesRawFragments(src []OpenAIResponsesRawFragment) []OpenAIResponsesRawFragment {
	if len(src) == 0 {
		return nil
	}

	out := make([]OpenAIResponsesRawFragment, len(src))
	for i := range src {
		out[i] = src[i]
		out[i].Raw = cloneRawMessage(src[i].Raw)
	}

	return out
}

func cloneRawMessage(src json.RawMessage) json.RawMessage {
	if len(src) == 0 {
		return nil
	}

	return append(json.RawMessage(nil), src...)
}
