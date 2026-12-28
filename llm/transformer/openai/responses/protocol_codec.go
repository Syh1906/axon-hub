package responses

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
)

// IsResponsesFormat excludes compact and native Images from transport adaptation.
func IsResponsesFormat(format llm.APIFormat) bool {
	return format == llm.APIFormatOpenAIResponse || format == llm.APIFormatOpenAIResponseWebSocket
}

func checkResponsesFormats(source, target llm.APIFormat) error {
	if !IsResponsesFormat(source) || !IsResponsesFormat(target) {
		return fmt.Errorf("%w: Responses transport formats required", transformer.ErrUnsupportedConversion)
	}
	return nil
}

type protocolResponseBody struct {
	ID     string  `json:"id"`
	Status *string `json:"status"`
	Error  *struct {
		Code string `json:"code"`
	} `json:"error"`
	// encoding/json discards excess array elements. Validate array or null
	// without copying large items that remain intact in the returned bytes.
	Output [0]struct{} `json:"output"`
}

// MarshalWireJSON encodes Responses wire data, never embedded HTML. Use it
// for nested request fragments too: RawMessage preserves existing escapes.
func MarshalWireJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buf.Bytes()[:buf.Len()-1], nil // Encode appends a newline.
}

// AdaptRequestBody preserves Responses fields without a generic-model roundtrip.
// It accepts normalized WS bodies or response.create frames. Lane routing belongs
// to the caller; stream_id is never forwarded upstream. This does not certify or
// expand continuation history and must precede provider sanitization/finalization.
func AdaptRequestBody(body []byte, source, target llm.APIFormat) ([]byte, error) {
	if err := checkResponsesFormats(source, target); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("%w: invalid Responses object: %w", transformer.ErrInvalidRequest, err)
	}
	var envelope struct {
		Model    string `json:"model"`
		Type     string `json:"type"`
		Generate *bool  `json:"generate"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("%w: invalid Responses fields: %w", transformer.ErrInvalidRequest, err)
	}
	if envelope.Model == "" {
		return nil, fmt.Errorf("%w: model is required", transformer.ErrInvalidRequest)
	}
	if envelope.Type != "" && (source != llm.APIFormatOpenAIResponseWebSocket || envelope.Type != "response.create") {
		return nil, fmt.Errorf("%w: response.create is required", transformer.ErrUnsupportedConversion)
	}
	if target == llm.APIFormatOpenAIResponse && envelope.Generate != nil && !*envelope.Generate {
		return nil, fmt.Errorf("%w: HTTP cannot perform WebSocket warmup", transformer.ErrUnsupportedConversion)
	}
	delete(fields, "type")
	delete(fields, "stream_id")
	delete(fields, "generate")
	if target == llm.APIFormatOpenAIResponseWebSocket {
		fields["type"] = json.RawMessage(`"response.create"`)
		if envelope.Generate != nil && !*envelope.Generate {
			fields["generate"] = json.RawMessage("false")
		}
	}
	encoded, err := MarshalWireJSON(fields)
	if err != nil {
		return nil, fmt.Errorf("%w: encode Responses object: %w", transformer.ErrInvalidRequest, err)
	}
	return encoded, nil
}

// AdaptResponseBody keeps provider response/item IDs and unknown fields verbatim.
// HTTP response bodies and aggregated WS responses share the same JSON object.
// A valid object is not evidence of complete or recoverable continuation history.
func AdaptResponseBody(body []byte, source, target llm.APIFormat) ([]byte, error) {
	if err := checkResponsesFormats(source, target); err != nil {
		return nil, err
	}
	var response protocolResponseBody
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("%w: invalid Responses response: %w", transformer.ErrInvalidResponse, err)
	}
	historyRefusal := response.Status != nil && *response.Status == "failed" && response.Error != nil && response.Error.Code == "previous_response_not_found"
	if response.ID == "" && !historyRefusal {
		return nil, fmt.Errorf("%w: provider response ID is required", transformer.ErrInvalidResponse)
	}
	return bytes.Clone(body), nil
}

// AdaptStreamEvent validates an isolated event, so completion must carry its own ID.
func AdaptStreamEvent(event *httpclient.StreamEvent, source, target llm.APIFormat) (*httpclient.StreamEvent, error) {
	adapter := NewStreamEventAdapter(source, target)
	return adapter.Adapt(event)
}

// StreamEventAdapter belongs to one upstream attempt, not a reusable connection.
type StreamEventAdapter struct {
	source, target llm.APIFormat
	sawResponseID  bool
}

func NewStreamEventAdapter(source, target llm.APIFormat) StreamEventAdapter {
	return StreamEventAdapter{source: source, target: target}
}

// Adapt leaves provider data untouched. Only the WS writer may repeat a
// previously delivered ID; history still requires a self-contained terminal.
func (a *StreamEventAdapter) Adapt(event *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
	if err := checkResponsesFormats(a.source, a.target); err != nil {
		return nil, err
	}
	if event == nil {
		return nil, fmt.Errorf("%w: event is nil", transformer.ErrInvalidResponse)
	}
	var envelope struct {
		Type     string                `json:"type"`
		Response *protocolResponseBody `json:"response"`
	}
	if err := json.Unmarshal(event.Data, &envelope); err != nil {
		return nil, fmt.Errorf("%w: invalid Responses event: %w", transformer.ErrInvalidResponse, err)
	}
	if envelope.Type == "" || (event.Type != "" && event.Type != envelope.Type) {
		return nil, fmt.Errorf("%w: event type is missing or inconsistent", transformer.ErrInvalidResponse)
	}
	response := envelope.Response
	if envelope.Type == "response.completed" || envelope.Type == "response.done" {
		explicitSuccess := response != nil && response.Status != nil && *response.Status == "completed"
		canRepeatID := a.sawResponseID && envelope.Type == "response.completed" && explicitSuccess
		if response == nil || response.ID == "" && !canRepeatID || response.Status != nil && !explicitSuccess {
			return nil, fmt.Errorf("%w: completed event requires a completed provider response", transformer.ErrInvalidResponse)
		}
	} else if response != nil && response.ID != "" && a.source == llm.APIFormatOpenAIResponse && a.target == llm.APIFormatOpenAIResponseWebSocket {
		a.sawResponseID = true
	}
	cloned := *event
	cloned.Type = envelope.Type
	cloned.Data = bytes.Clone(event.Data)
	cloned.Headers = event.Headers.Clone()
	return &cloned, nil
}
