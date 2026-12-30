package responses

import (
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

// DetectCachedTokensReported reports whether the raw Responses usage JSON at
// usagePath explicitly includes a non-negative input_tokens_details.cached_tokens value.
func DetectCachedTokensReported(raw []byte, usagePath string) bool {
	v := gjson.GetBytes(raw, usagePath+".input_tokens_details.cached_tokens")
	return v.Type == gjson.Number && v.Num >= 0
}

type Usage struct {
	InputTokens       int64 `json:"input_tokens"`
	InputTokenDetails struct {
		AudioTokens int64  `json:"audio_tokens,omitempty"`
		ImageTokens *int64 `json:"image_tokens,omitempty"`
		// CacheWriteTokens is the number of input tokens written to the prompt cache.
		CacheWriteTokens int64 `json:"cache_write_tokens"`
		// CachedTokens is the number of input tokens retrieved from the prompt cache.
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens       int64 `json:"output_tokens"`
	OutputTokenDetails struct {
		AudioTokens     int64 `json:"audio_tokens,omitempty"`
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int64    `json:"total_tokens"`
	Cost        *float64 `json:"cost,omitempty"`
}

func (u *Usage) ToUsage() *llm.Usage {
	return &llm.Usage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.TotalTokens,
		PromptTokensDetails: &llm.PromptTokensDetails{
			AudioTokens:       u.InputTokenDetails.AudioTokens,
			ImageTokens:       u.InputTokenDetails.ImageTokens,
			CachedTokens:      u.InputTokenDetails.CachedTokens,
			WriteCachedTokens: u.InputTokenDetails.CacheWriteTokens,
		},
		CompletionTokensDetails: &llm.CompletionTokensDetails{
			AudioTokens:     u.OutputTokenDetails.AudioTokens,
			ReasoningTokens: u.OutputTokenDetails.ReasoningTokens,
		},
	}
}

// ConvertLLMUsageToResponsesUsage converts llm.Usage to Responses API Usage.
func ConvertLLMUsageToResponsesUsage(usage *llm.Usage) *Usage {
	if usage == nil {
		return nil
	}

	result := &Usage{
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
		TotalTokens:  usage.TotalTokens,
		Cost:         usage.Cost,
	}

	if usage.PromptTokensDetails != nil {
		result.InputTokenDetails.AudioTokens = usage.PromptTokensDetails.AudioTokens
		if images := usage.PromptTokensDetails.ImageTokens; images != nil && *images != 0 {
			result.InputTokenDetails.ImageTokens = images
		}
		result.InputTokenDetails.CachedTokens = usage.PromptTokensDetails.CachedTokens
		result.InputTokenDetails.CacheWriteTokens = usage.PromptTokensDetails.WriteCachedTokens
	}

	if usage.CompletionTokensDetails != nil {
		result.OutputTokenDetails.AudioTokens = usage.CompletionTokensDetails.AudioTokens
		result.OutputTokenDetails.ReasoningTokens = usage.CompletionTokensDetails.ReasoningTokens
	}

	return result
}
