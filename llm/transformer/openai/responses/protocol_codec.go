package responses

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-json-experiment/json/jsontext"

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

// scanResponsesTopLevel validates the JSON object and extracts only the four
// envelope keys without allocating or copying multi-megabyte input arrays.
// When any duplicate top-level key or non-canonical case envelope key is seen,
// ambiguous is returned true so AdaptRequestBody falls back to legacy full
// struct/map decoding and canonical re-encoding.
func scanResponsesTopLevel(body []byte) (modelRaw, typeRaw, generateRaw json.RawMessage, hasType, hasStreamID, hasGenerate, ambiguous bool, err error) {
	// bytes.NewBuffer lets jsontext scan body in place without allocating a growing read buffer.
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		if err == nil {
			err = errors.New("expected JSON object")
		}
		return nil, nil, nil, false, false, false, false, err
	}
	seen := make(map[string]struct{}, 16)
	for dec.PeekKind() != '}' {
		keyTok, readErr := dec.ReadToken()
		if readErr != nil || keyTok.Kind() != '"' {
			if readErr == nil {
				readErr = errors.New("expected object key")
			}
			return nil, nil, nil, false, false, false, false, readErr
		}
		key := keyTok.String()
		if _, dup := seen[key]; dup {
			ambiguous = true
		} else {
			seen[key] = struct{}{}
		}
		switch key {
		case "model":
			val, valErr := dec.ReadValue()
			if valErr != nil {
				return nil, nil, nil, false, false, false, false, valErr
			}
			modelRaw = bytes.Clone(val)
		case "type":
			val, valErr := dec.ReadValue()
			if valErr != nil {
				return nil, nil, nil, false, false, false, false, valErr
			}
			typeRaw, hasType = bytes.Clone(val), true
		case "stream_id":
			if skipErr := dec.SkipValue(); skipErr != nil {
				return nil, nil, nil, false, false, false, false, skipErr
			}
			hasStreamID = true
		case "generate":
			val, valErr := dec.ReadValue()
			if valErr != nil {
				return nil, nil, nil, false, false, false, false, valErr
			}
			generateRaw, hasGenerate = bytes.Clone(val), true
		default:
			if strings.EqualFold(key, "model") || strings.EqualFold(key, "type") ||
				strings.EqualFold(key, "stream_id") || strings.EqualFold(key, "generate") {
				ambiguous = true
			}
			if skipErr := dec.SkipValue(); skipErr != nil {
				return nil, nil, nil, false, false, false, false, skipErr
			}
		}
	}
	if _, err = dec.ReadToken(); err != nil {
		return nil, nil, nil, false, false, false, false, err
	}
	if _, err = dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected trailing JSON token")
		}
		return nil, nil, nil, false, false, false, false, err
	}
	return modelRaw, typeRaw, generateRaw, hasType, hasStreamID, hasGenerate, ambiguous, nil
}

// AdaptRequestBody preserves Responses fields without a generic-model roundtrip.
// It accepts normalized WS bodies or response.create frames. Lane routing belongs
// to the caller; stream_id is never forwarded upstream. This does not certify or
// expand continuation history and must precede provider sanitization/finalization.
// On the HTTP zero-copy fast path, the returned slice may alias body and must be
// treated as read-only by callers.
func AdaptRequestBody(body []byte, source, target llm.APIFormat) ([]byte, error) {
	if err := checkResponsesFormats(source, target); err != nil {
		return nil, err
	}
	modelRaw, typeRaw, generateRaw, hasType, hasStreamID, hasGenerate, ambiguous, err := scanResponsesTopLevel(body)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid Responses object: %w", transformer.ErrInvalidRequest, err)
	}
	var model, envelopeType string
	var generate *bool
	if !ambiguous {
		if len(modelRaw) > 0 {
			if err = json.Unmarshal(modelRaw, &model); err != nil {
				return nil, fmt.Errorf("%w: invalid Responses fields: %w", transformer.ErrInvalidRequest, err)
			}
		}
		if len(typeRaw) > 0 {
			if err = json.Unmarshal(typeRaw, &envelopeType); err != nil {
				return nil, fmt.Errorf("%w: invalid Responses fields: %w", transformer.ErrInvalidRequest, err)
			}
		}
		if len(generateRaw) > 0 {
			if err = json.Unmarshal(generateRaw, &generate); err != nil {
				return nil, fmt.Errorf("%w: invalid Responses fields: %w", transformer.ErrInvalidRequest, err)
			}
		}
		if model == "" {
			return nil, fmt.Errorf("%w: model is required", transformer.ErrInvalidRequest)
		}
		if envelopeType != "" && (source != llm.APIFormatOpenAIResponseWebSocket || envelopeType != "response.create") {
			return nil, fmt.Errorf("%w: response.create is required", transformer.ErrUnsupportedConversion)
		}
		if target == llm.APIFormatOpenAIResponse && generate != nil && !*generate {
			return nil, fmt.Errorf("%w: HTTP cannot perform WebSocket warmup", transformer.ErrUnsupportedConversion)
		}
		// Fast path: unambiguous HTTP target with no WS-only envelope keys needs
		// zero copy or re-encoding, preserving body bytes and bodyInspection caches.
		if target == llm.APIFormatOpenAIResponse && !hasType && !hasStreamID && !hasGenerate {
			return body, nil
		}
	}
	// Slow path (or ambiguous duplicate/non-canonical keys): fall back to full
	// encoding/json struct + map validation and canonical re-encoding.
	var envelope struct {
		Model    string `json:"model"`
		Type     string `json:"type"`
		Generate *bool  `json:"generate"`
	}
	if err = json.Unmarshal(body, &envelope); err != nil {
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
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("%w: invalid Responses object: %w", transformer.ErrInvalidRequest, err)
	}
	for k := range fields {
		if strings.EqualFold(k, "type") || strings.EqualFold(k, "stream_id") || strings.EqualFold(k, "generate") {
			delete(fields, k)
		}
	}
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
