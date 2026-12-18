package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// 透传和历史恢复会换回原始 input。只在本次尝试确实调整过档位时更新最后一个有效位置。
func applyResponsesEffort(p *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("responses_effort", func(_ context.Context, r *httpclient.Request) (*httpclient.Request, error) {
		if p.responsesEffort == "" || !isResponsesFormat(llm.APIFormat(r.APIFormat)) || r.APIFormat == string(llm.APIFormatOpenAIResponseCompact) {
			return r, nil
		}
		c := p.state.ResponsesContinuation
		if !p.state.PassThroughApplied && (c == nil || c.previous == "") {
			return r, nil
		}
		path := p.responsesEffortPath
		current := gjson.GetBytes(r.Body, path)
		if current.Str == p.responsesEffort {
			return r, nil
		}
		if path != "reasoning.effort" && !current.Exists() {
			return nil, fmt.Errorf("%w: missing %s in configuration_update", transformer.ErrInvalidRequest, path)
		}
		body, err := sjson.SetBytes(r.Body, path, p.responsesEffort)
		if err != nil {
			return nil, err
		}
		r.Body, r.JSONBody = body, body
		return r, nil
	})
}

func validateResponsesReasoning(p *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("validate_responses_reasoning", func(_ context.Context, r *httpclient.Request) (*httpclient.Request, error) {
		if !isResponsesFormat(llm.APIFormat(r.APIFormat)) || r.APIFormat == string(llm.APIFormatOpenAIResponseCompact) {
			return r, nil
		}
		body, err := p.prepareResponsesReasoning(r.Body)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(body, r.Body) {
			r.Body, r.JSONBody = body, body
			r.Headers.Del("Content-Length")
		}
		return r, nil
	})
}

func (p *PersistentOutboundTransformer) prepareResponsesReasoning(body []byte) ([]byte, error) {
	family := llm.CodexModelFamily(gjson.GetBytes(body, "model").Str)
	if p.persistentReasoning || bytes.Contains(body, []byte(`"persistent"`)) {
		active, err := responses.ValidatePersistentReasoning(body, p.persistentReasoning)
		if err != nil {
			return nil, err
		}
		if active && family != "" && family != "gpt-6.3-astra" {
			return nil, fmt.Errorf("%w: reasoning.experimental.persistent is unavailable for %s", transformer.ErrInvalidRequest, family)
		}
		if active && gjson.GetBytes(body, "store").Type == gjson.False {
			body, err = includeEncryptedReasoning(body)
			if err != nil {
				return nil, err
			}
		}
	}
	if family != "gpt-6.3-astra" {
		return body, nil
	}
	effort := responses.EffectiveReasoningEffort(body)
	switch {
	case effort == "", effort == "persistent", llm.SupportsAstra63Effort(effort):
	case effort == "disabled":
		if ch := p.GetCurrentChannel(); ch == nil || ch.Type != channel.TypeCodex {
			return nil, fmt.Errorf("%w: unsupported reasoning.effort disabled for public Responses", transformer.ErrInvalidRequest)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported reasoning.effort for gpt-6.3-astra", transformer.ErrInvalidRequest)
	}
	if gjson.GetBytes(body, "service_tier").Str == "ultrafast" {
		return nil, fmt.Errorf("%w: unsupported service_tier ultrafast for gpt-6.3-astra", transformer.ErrInvalidRequest)
	}
	for _, field := range []string{"temperature", "top_p", "top_logprobs"} {
		if gjson.GetBytes(body, field).Type != gjson.Null {
			return nil, fmt.Errorf("%w: unsupported %s for gpt-6.3-astra", transformer.ErrInvalidRequest, field)
		}
	}
	if gjson.GetBytes(body, `include.#(=="message.output_text.logprobs")`).Exists() {
		return nil, fmt.Errorf("%w: unsupported include message.output_text.logprobs for gpt-6.3-astra", transformer.ErrInvalidRequest)
	}
	return body, nil
}

// 无状态续聊由客户端回传加密推理条目。首轮和后续请求都需要保留该输出。
func includeEncryptedReasoning(body []byte) ([]byte, error) {
	const encrypted = "reasoning.encrypted_content"
	var fields []string
	if include := gjson.GetBytes(body, "include"); include.Exists() {
		if err := json.Unmarshal([]byte(include.Raw), &fields); err != nil {
			return nil, fmt.Errorf("%w: invalid include: %w", transformer.ErrInvalidRequest, err)
		}
		if slices.Contains(fields, encrypted) {
			return body, nil
		}
	}
	return sjson.SetBytes(body, "include", append(fields, encrypted))
}

// Only the provider's completed response confirms an effort. Intermediate deltas
// and client disconnects do not turn the requested value into a reported value.
func observeResponseEffort(exec *ent.RequestExecution, kind string, body []byte, stream bool) {
	if exec == nil || !responses.IsResponsesFormat(llm.APIFormat(exec.Format)) {
		return
	}
	effort := responses.ReportedReasoningEffort(body, kind, stream)
	if effort == "" {
		return
	}
	if exec.ReasoningEvidence == nil {
		exec.ReasoningEvidence = &objects.RequestReasoningEvidence{}
	}
	exec.ReasoningEvidence.Reported = effort
}
