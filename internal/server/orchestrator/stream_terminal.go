package orchestrator

import (
	"context"
	"errors"
	"net/http"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// responseStatusCanceledAlternate preserves an accepted provider wire value.
const responseStatusCanceledAlternate = "cancelled" //nolint:misspell // Preserve the provider protocol spelling.

func (s *PersistenceState) observeStreamTerminal(event *httpclient.StreamEvent) {
	if err := streamTerminalError(event); err != nil {
		s.StreamTerminalError = err
		s.StreamCompleted = false
	}
}

// A conflicting provider status can count against channel health, but it
// still cannot prove a billable invocation in the absence of final usage.
func failedContinuation(err error) bool {
	failure, ok := errors.AsType[*llm.ResponseError](err)
	return ok && failure.Detail.Code == "previous_response_not_found"
}

func ambiguousContinuationFailure() error {
	return &llm.ResponseError{StatusCode: http.StatusBadGateway, Detail: llm.ErrorDetail{
		Code: "previous_response_not_found", Type: "upstream_response_error", Message: "Ambiguous upstream continuation failure",
	}}
}

func streamTerminalError(event *httpclient.StreamEvent) error {
	if event == nil {
		return nil
	}
	kind := event.Type
	if kind == "" || kind == "message" {
		kind = gjson.GetBytes(event.Data, "type").String()
	}
	if kind == "error" {
		if responses.AmbiguousContinuationError(event.Data) {
			return ambiguousContinuationFailure()
		}
		detail := gjson.GetBytes(event.Data, "error")
		if detail.Get("code").Str != "previous_response_not_found" && gjson.GetBytes(event.Data, "code").Str != "previous_response_not_found" {
			return nil
		}
		message := detail.Get("message").String()
		if message == "" {
			message = gjson.GetBytes(event.Data, "message").String()
		}
		return responseStatusError("failed", llm.ErrorDetail{
			Code: "previous_response_not_found", Message: message, Type: detail.Get("type").String(), Param: detail.Get("param").String(),
		}, event.Data, detail)
	}
	status := gjson.GetBytes(event.Data, "response.status").String()
	if status == "" {
		switch kind {
		case "response.failed":
			status = "failed"
		case "response.incomplete":
			status = "incomplete"
		case "response." + responseStatusCanceledAlternate, "response.canceled":
			status = responseStatusCanceledAlternate
		}
	}
	// Converted chat-completion streams also carry explicit failure reasons.
	if status == "" {
		for _, choice := range gjson.GetBytes(event.Data, "choices").Array() {
			switch choice.Get("finish_reason").String() {
			case "error":
				status = "failed"
			case responseStatusCanceledAlternate, "canceled":
				status = responseStatusCanceledAlternate
			}
		}
	}
	if status == "" || status == "completed" || status == "in_progress" {
		return nil
	}
	if status == "failed" && responses.AmbiguousContinuationError(event.Data) {
		return ambiguousContinuationFailure()
	}
	detail := gjson.GetBytes(event.Data, "response.error")
	return responseStatusError(status, llm.ErrorDetail{
		Message: detail.Get("message").String(),
		Code:    detail.Get("code").String(),
		Type:    detail.Get("type").String(),
		Param:   detail.Get("param").String(),
	}, event.Data, detail)
}

// Read provider status before protocol conversion can replace it with a tool-call
// or length finish reason. Other APIs keep their existing completion semantics.
func nonStreamingResponseError(format llm.APIFormat, body []byte) error {
	if !isResponsesFormat(format) {
		return nil
	}
	status := gjson.GetBytes(body, "status").String()
	if status != "failed" && status != "incomplete" && status != "canceled" && status != responseStatusCanceledAlternate {
		return nil
	}
	detail := gjson.GetBytes(body, "error")
	return responseStatusError(status, llm.ErrorDetail{
		Message: detail.Get("message").String(),
		Code:    detail.Get("code").String(),
		Type:    detail.Get("type").String(),
		Param:   detail.Get("param").String(),
	}, nil, detail)
}

func responseStatusError(status string, detail llm.ErrorDetail, event []byte, rawError gjson.Result) error {
	if status != "failed" && status != "incomplete" && status != "canceled" && status != responseStatusCanceledAlternate {
		return nil
	}
	if detail.Message == "" {
		detail.Message = "upstream response ended with status " + status
	}
	if detail.Code == "" {
		detail.Code = status
	}
	if detail.Type == "" {
		detail.Type = "upstream_response_error"
	}
	statusCode := http.StatusBadGateway
	if detail.Code == "invalid_encrypted_content" || detail.Code == "previous_response_not_found" {
		statusCode = http.StatusBadRequest
	}
	err := &llm.ResponseError{StatusCode: responses.ErrorStatus(statusCode, event, rawError), Detail: detail}
	if status == "canceled" || status == responseStatusCanceledAlternate {
		return errors.Join(context.Canceled, err)
	}
	return err
}
