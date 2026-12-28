package responses

import (
	"net/http"
	"strconv"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

const responsesToolCallCompletedMetadataKey = "responses_tool_call_completed"

// AmbiguousContinuationError is for accounting and error masking, never
// authorization to replay. On malformed error events a first- or last-value
// lookup alone can miss a refusal that another consumer will see.
func AmbiguousContinuationError(event []byte) bool {
	if jsontext.Value(event).IsValid() {
		return false
	}
	object := gjson.ParseBytes(event)
	return hasContinuationCodeAt(object, "code") || hasContinuationCodeAt(object, "error", "code") ||
		hasContinuationCodeAt(object, "response", "error", "code")
}

func hasContinuationCodeAt(object gjson.Result, path ...string) bool {
	if len(path) == 0 {
		return object.Str == "previous_response_not_found"
	}
	found := false
	object.ForEach(func(key, value gjson.Result) bool {
		found = key.Str == path[0] && hasContinuationCodeAt(value, path[1:]...)
		return !found
	})
	return found
}

type responseErrorStatus struct {
	code  int
	valid bool
	// Conflicting 400/409 values can still identify a business error for
	// route health, but cannot authorize replay.
	onlyRefusalStatuses bool
}

func eventErrorStatus(raw []byte, detail gjson.Result) responseErrorStatus {
	result := responseErrorStatus{valid: true, onlyRefusalStatuses: true}
	for _, field := range [...]gjson.Result{gjson.GetBytes(raw, "status"), gjson.GetBytes(raw, "status_code"), detail.Get("status"), detail.Get("status_code")} {
		if !field.Exists() {
			continue
		}
		code, err := strconv.Atoi(field.Raw)
		if field.Type != gjson.Number || err != nil || code < http.StatusBadRequest || code > 599 {
			result.onlyRefusalStatuses = false
			result.valid = false
			continue
		}
		if code != http.StatusBadRequest && code != http.StatusConflict {
			result.onlyRefusalStatuses = false
		}
		if result.code != 0 && result.code != code {
			result.valid = false
		}
		// A conflicting server or auth error outranks either refusal status.
		if result.code == 0 || result.code == http.StatusBadRequest || result.code == http.StatusConflict && code != http.StatusBadRequest {
			result.code = code
		}
	}
	return result
}

func (s responseErrorStatus) ambiguousRefusal() bool {
	return !s.valid && (s.code == 0 || s.code == http.StatusBadRequest || s.code == http.StatusConflict)
}

// ErrorStatus resolves the provider's optional event and nested error statuses.
// Malformed evidence cannot establish a session-only refusal.
// For a non-stream response, pass a nil event and only the error detail.
func ErrorStatus(fallback int, event []byte, detail gjson.Result) int {
	status := eventErrorStatus(event, detail)
	if status.ambiguousRefusal() {
		return http.StatusBadGateway
	}
	if status.code != 0 {
		return status.code
	}
	return fallback
}

func failedResponseError(response *Response, event []byte, rawError gjson.Result) *llm.ResponseError {
	detail := llm.ErrorDetail{Type: "upstream_response_error", Code: "failed", Message: "upstream response ended with status failed"}
	if response != nil && response.Error != nil {
		if response.Error.Type != "" {
			detail.Type = response.Error.Type
		}
		if response.Error.Code != "" {
			detail.Code = response.Error.Code
		}
		if response.Error.Message != "" {
			detail.Message = response.Error.Message
		}
		detail.Param = response.Error.Param
	}
	fallback := http.StatusBadGateway
	if detail.Code == "previous_response_not_found" {
		fallback = http.StatusBadRequest
	}
	return &llm.ResponseError{StatusCode: ErrorStatus(fallback, event, rawError), Detail: detail}
}

// The terminal event must agree with the response status, including when the
// upstream response passed through another API format before reaching us.
func responseTerminalEventType(status *string) StreamEventType {
	if status != nil {
		switch *status {
		case "failed":
			return StreamEventTypeResponseFailed
		case "incomplete":
			return StreamEventTypeResponseIncomplete
		case "canceled", "cancelled":
			return StreamEventTypeResponseCancelled
		}
	}
	return StreamEventTypeResponseCompleted
}
