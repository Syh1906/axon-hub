package objects

import (
	"fmt"
	"io"
	"strconv"
)

// ResponsesHeartbeatMode concerns upstream pooled sockets only. The empty
// value in older channel settings must not start network probes.
type ResponsesHeartbeatMode string

const (
	ResponsesHeartbeatOff     ResponsesHeartbeatMode = "off"
	ResponsesHeartbeatObserve ResponsesHeartbeatMode = "observe"
	ResponsesHeartbeatEnforce ResponsesHeartbeatMode = "enforce"
)

func (m ResponsesHeartbeatMode) Validate() error {
	switch m {
	case "", ResponsesHeartbeatOff, ResponsesHeartbeatObserve, ResponsesHeartbeatEnforce:
		return nil
	default:
		return fmt.Errorf("invalid Responses heartbeat mode: %q", m)
	}
}

func (m ResponsesHeartbeatMode) MarshalGQL(w io.Writer) {
	if m == "" {
		m = ResponsesHeartbeatOff
	}
	_, _ = io.WriteString(w, strconv.Quote(string(m)))
}

func (m *ResponsesHeartbeatMode) UnmarshalGQL(value any) error {
	// gqlgen passes null to this value field. Only an explicit off disables
	// a previously enabled channel during a full settings update.
	if value == nil {
		*m = ""
		return nil
	}
	v, ok := value.(string)
	if !ok || v == "" {
		return fmt.Errorf("invalid Responses heartbeat mode: %v", value)
	}
	mode := ResponsesHeartbeatMode(v)
	if err := mode.Validate(); err != nil {
		return err
	}
	*m = mode
	return nil
}

type ResponsesTransportMode string

const (
	ResponsesTransportAuto     ResponsesTransportMode = "AUTO"
	ResponsesTransportPreferWS ResponsesTransportMode = "PREFER_WS"
	ResponsesTransportWSOnly   ResponsesTransportMode = "WS_ONLY"
)

func (m ResponsesTransportMode) Validate() error {
	switch m {
	case "", ResponsesTransportAuto, ResponsesTransportPreferWS, ResponsesTransportWSOnly:
		return nil
	default:
		return fmt.Errorf("invalid Responses transport mode: %q", m)
	}
}

func (m ResponsesTransportMode) MarshalGQL(w io.Writer) {
	value := string(m)
	if m == "" {
		value = string(ResponsesTransportAuto)
	}
	_, _ = io.WriteString(w, strconv.Quote(value))
}

func (m *ResponsesTransportMode) UnmarshalGQL(value any) error {
	v, ok := value.(string)
	if !ok || v == "" {
		return fmt.Errorf("invalid Responses transport mode: %v", value)
	}
	mode := ResponsesTransportMode(v)
	if err := mode.Validate(); err != nil {
		return err
	}
	*m = mode
	return nil
}
