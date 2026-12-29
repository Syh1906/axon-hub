package responses

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm/httpclient"
)

func reportWebSocketFailure(policy *httpclient.ResponsesWebSocketPolicy, stage string, err error) {
	if policy == nil || policy.Observe == nil {
		return
	}
	result := httpclient.WebSocketObservation{Stage: stage, Reason: "connection_failed"}
	var response *httpclient.Error
	var closed *websocket.CloseError
	switch {
	case errors.As(err, &response):
		result.Status = response.StatusCode
		switch {
		case response.StatusCode == http.StatusBadRequest:
			result.Reason = "handshake_bad_request"
		case stage == "handshake" && isUpgradeRejection(response):
			result.Reason = "upgrade_rejected"
		case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
			result.Reason = "auth_error"
		case response.StatusCode == http.StatusTooManyRequests:
			result.Reason = "rate_limited"
			result.RetryAfter, _ = httpclient.ParseRetryAfter(err)
		}
	case errors.As(err, &closed):
		result.Status = closed.Code
		if closed.Code == websocket.CloseTryAgainLater && strings.EqualFold(strings.TrimSpace(closed.Text), "no available account") {
			result.Reason = "no_available_account"
		} else {
			result.Reason = "connection_closed"
		}
	}
	policy.Observe(result)
}

type webSocketEvidence struct {
	policy      *httpclient.ResponsesWebSocketPolicy
	id          string
	content     bool
	conflicting bool
}

func (e *webSocketEvidence) event(typ string, body []byte) {
	if e.policy == nil || e.policy.Observe == nil {
		return
	}
	if typ == "response.completed" || typ == "response.done" {
		switch status := gjson.GetBytes(body, "response.status").Str; status {
		case "failed", "incomplete", "cancelled", "canceled":
			typ = "response." + status
		}
	}
	e.responseID(gjson.GetBytes(body, "response_id"))
	e.responseID(gjson.GetBytes(body, "response.id"))
	switch typ {
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		e.content = e.content || gjson.GetBytes(body, "delta").Str != ""
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		e.content = e.content || gjson.GetBytes(body, "text").Str != ""
	case "response.refusal.done":
		e.content = e.content || gjson.GetBytes(body, "refusal").Str != ""
	case "response.function_call_arguments.done":
		e.content = e.content || gjson.GetBytes(body, "arguments").Str != ""
	case "response.custom_tool_call_input.done":
		e.content = e.content || gjson.GetBytes(body, "input").Str != ""
	case "response.content_part.done", "response.reasoning_summary_part.done":
		e.content = e.content || meaningfulWSItem(gjson.GetBytes(body, "part"))
	case "response.output_item.done":
		e.content = e.content || meaningfulWSItem(gjson.GetBytes(body, "item"))
	case "response.completed", "response.done":
		res := gjson.GetBytes(body, "response")
		id := res.Get("id").Str
		reason := "model_failed"
		if !e.conflicting && id != "" && res.Get("status").Str == "completed" {
			reason = "empty_output"
			if e.content || meaningfulWSOutput(res.Get("output")) {
				reason = "verified"
			}
		}
		e.policy.Observe(httpclient.WebSocketObservation{Stage: "model", Reason: reason})
	case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		status, reason := webSocketFailureReason(typ, body)
		if e.policy.Probe {
			reason = "model_failed"
		}
		if reason != "" {
			e.policy.Observe(httpclient.WebSocketObservation{Stage: "model", Reason: reason, Status: status})
		}
	}
}

func (e *webSocketEvidence) responseID(id gjson.Result) {
	if !id.Exists() {
		return
	}
	if id.Type != gjson.String || id.Str == "" || strings.TrimSpace(id.Str) != id.Str || e.id != "" && e.id != id.Str {
		e.conflicting = true
		return
	}
	e.id = id.Str
}

func webSocketFailureReason(typ string, body []byte) (int, string) {
	detail := gjson.GetBytes(body, "error")
	if typ != "error" {
		detail = gjson.GetBytes(body, "response.error")
	}
	parsed := eventErrorStatus(body, detail)
	status := parsed.code
	if !parsed.valid {
		if parsed.onlyRefusalStatuses && typ == "error" && isWebSocketRecoveryEvent(body) {
			return status, ""
		}
		return status, "model_failed"
	}
	if typ == "response.incomplete" || typ == "response.cancelled" || typ == "response.canceled" {
		return status, ""
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return status, "auth_error"
	case http.StatusTooManyRequests:
		return status, "rate_limited"
	case 0:
		// Providers may send only a structured error code, without a status.
		for _, code := range []string{detail.Get("code").Str, gjson.GetBytes(body, "code").Str, detail.Get("type").Str} {
			switch code {
			case "rate_limit_exceeded", "rate_limit_error":
				return 0, "rate_limited"
			case "invalid_api_key", "authentication_error", "permission_denied":
				return 0, "auth_error"
			case "previous_response_not_found", "invalid_request_error", "invalid_encrypted_content", "context_length_exceeded":
				return 0, ""
			}
		}
		// A duplicate code can obscure a session error. It cannot authorize
		// replay, but by itself does not disprove an existing WS connection.
		if AmbiguousContinuationError(body) {
			return 0, ""
		}
	default:
		if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
			return status, ""
		}
	}
	return status, "model_failed"
}

func meaningfulWSOutput(output gjson.Result) bool {
	if !output.IsArray() {
		return false
	}
	found := false
	output.ForEach(func(_, item gjson.Result) bool {
		found = meaningfulWSItem(item)
		return !found
	})
	return found
}

func meaningfulWSItem(item gjson.Result) bool {
	if status := item.Get("status"); status.Exists() && status.Str != "completed" {
		return false
	}
	kind := item.Get("type").Str
	switch kind {
	case "function_call", "custom_tool_call":
		// A named invocation proves output even when its payload is omitted;
		// history replay applies its own, stricter completeness checks.
		return item.Get("name").Str != "" && item.Get("call_id").Str != ""
	case "tool_search_call":
		execution := item.Get("execution").Str
		return item.Get("arguments").IsObject() && (execution == "server" || execution == "client" && item.Get("call_id").Str != "")
	case "video_metadata_call", "video_read_call":
		execution := item.Get("execution").Str
		return item.Get("call_id").Str != "" && (execution == "server" || execution == "client" && item.Get("video_id").Str != "")
	case "output_text", "text", "reasoning_text", "summary_text":
		return item.Get("text").Str != ""
	case "refusal":
		return item.Get("refusal").Str != ""
	case "reasoning":
		if item.Get("encrypted_content").Str != "" || meaningfulWSOutput(item.Get("reasoning_content")) {
			return true
		}
		fallthrough
	case "message":
		return meaningfulWSOutput(item.Get("content")) || meaningfulWSOutput(item.Get("summary"))
	case "image_generation_call":
		return item.Get("result").Str != ""
	case "compaction", "compaction_summary":
		return item.Get("encrypted_content").Str != ""
	case "web_search_call":
		return item.Get("id").Str != "" && item.Get("action.type").Str != "" &&
			(item.Get("action.query").Str != "" || item.Get("action.queries.#").Int() > 0 || item.Get("action.url").Str != "")
	}
	return false
}
