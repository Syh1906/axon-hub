package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	responsesSessionTTL         = 2 * time.Hour
	responsesSessionMaxRecords  = 2048
	responsesSessionMaxBytes    = 64 << 20
	responsesSessionMaxResponse = 16 << 20
)

type responsesSessionStore struct {
	mu         sync.Mutex
	byResponse map[responsesSessionKey]*responsesSessionRecord
	totalBytes int
	load       responsesSessionLoadFunc
	save       func(context.Context, []byte, []byte)
	known      func(context.Context, string) (bool, error)
}

type responsesSessionLoadFunc func(ctx context.Context, responseID string) (requestBody, responseBody []byte, found bool, err error)

type responsesSessionKey struct {
	scope      string
	responseID string
}

type responsesSessionRecord struct {
	input        []json.RawMessage
	output       []json.RawMessage
	sessionID    string
	affinitySeed *string
	updatedAt    time.Time
	size         int
	complete     bool
	origin       shared.ResponsesOrigin
	pendingVideo bool
}

func newResponsesSessionStore(loaders ...responsesSessionLoadFunc) *responsesSessionStore {
	store := new(responsesSessionStore)
	store.byResponse = make(map[responsesSessionKey]*responsesSessionRecord)
	if len(loaders) > 0 {
		store.load = loaders[0]
	}
	return store
}

func (s *responsesSessionStore) prepare(ctx context.Context, body []byte) ([]byte, string, error) {
	prepared, sessionID, _, err := s.prepareEnvelope(ctx, body, nil)
	return prepared, sessionID, err
}

// A verified HTTP-to-WS turn may keep its ID only while admission can run on
// the submitted turn. Custom hooks and history-dependent checks get full input.
func (s *responsesSessionStore) prepareEnvelope(ctx context.Context, body []byte, allowDelta func(shared.ResponsesOrigin) bool) ([]byte, string, int, error) {
	sessionID, _ := shared.GetSessionID(ctx)
	// Only continuation and history normalization can change the envelope.
	if !bytes.Contains(body, []byte(`"previous_response_id"`)) && !bytes.Contains(body, []byte(`"status"`)) && !bytes.Contains(body, []byte(`\u`)) {
		return body, responseSessionID(sessionID), 0, nil
	}
	var current map[string]json.RawMessage
	if json.Unmarshal(body, &current) != nil || current == nil {
		// Invalid request bodies are validated by the normal request parser;
		// session restoration must pass them through without changing the error.
		//nolint:nilerr
		return body, responseSessionID(sessionID), 0, nil
	}

	normalizedInput, inputChanged := normalizeResponseSessionInput(current["input"])
	if inputChanged {
		current["input"] = normalizedInput
	}

	previousID := responseSessionString(current["previous_response_id"])
	if previousID == "" {
		return encodePreparedResponsesBody(body, current, inputChanged), responseSessionID(sessionID), 0, nil
	}

	// A successfully observed upstream socket owns this ID. Preserve the delta
	// for target selection; a changed or lost socket requires scoped recovery.
	owner := s.lookup(ctx, previousID)
	ownsSocket := owner != nil && owner.origin.Generation != 0 && owner.origin.Format == "openai/responses-ws"
	// A custom affinity header participates in the pool key. Restore its
	// source with the scoped socket owner even for metadata-only records.
	if ownsSocket && owner.affinitySeed != nil {
		if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
			attempt.AffinitySeed = owner.affinitySeed
		}
	}
	if ownsSocket && allowDelta != nil && allowDelta(owner.origin) {
		if owner.sessionID != "" {
			sessionID = owner.sessionID
		}
		return encodePreparedResponsesBody(body, current, inputChanged), responseSessionID(sessionID), 0, nil
	}
	record, err := s.lookupOrLoad(ctx, previousID)
	if err != nil {
		if ownsSocket && allowDelta != nil {
			return nil, responseSessionID(sessionID), 0, fmt.Errorf("%w: %w", shared.ResponsesRecoveryError(), err)
		}
		return encodePreparedResponsesBody(body, current, inputChanged), responseSessionID(sessionID), 0, err
	}
	if record == nil || !record.complete {
		if ownsSocket && allowDelta != nil {
			return nil, responseSessionID(sessionID), 0, shared.ResponsesRecoveryError()
		}
		return encodePreparedResponsesBody(body, current, inputChanged), responseSessionID(sessionID), 0, nil
	}
	if record.sessionID != "" {
		sessionID = record.sessionID
	}
	sessionID = responseSessionID(sessionID)

	merged := current // decoded for this request; retained history stays immutable

	baseItems, _ := normalizeResponseSessionItems(record.input)
	normalizedOutput, _ := normalizeResponseSessionItems(record.output)
	baseItems = append(baseItems, normalizedOutput...)
	historyItems := len(baseItems)
	baseItems = append(baseItems, responseSessionInputItems(current["input"])...)
	if len(baseItems) > 0 {
		encoded, err := responses.MarshalWireJSON(baseItems)
		if err != nil {
			return body, sessionID, 0, err
		}
		merged["input"] = encoded
	} else {
		delete(merged, "input")
	}
	delete(merged, "previous_response_id")

	encoded, err := responses.MarshalWireJSON(merged)
	if err != nil {
		return body, sessionID, 0, err
	}

	return encoded, sessionID, historyItems, nil
}

func (s *responsesSessionStore) lookupOrLoad(ctx context.Context, responseID string) (*responsesSessionRecord, error) {
	if scope, ok := shared.GetSessionScope(ctx); !ok || strings.TrimSpace(scope) == "" {
		return nil, nil
	}
	type turn struct {
		record *responsesSessionRecord
	}
	metadata := s.lookup(ctx, responseID)
	var turns []turn
	visited := make(map[string]bool)
	var base []json.RawMessage
	sessionID, _ := shared.GetSessionID(ctx)
	for id := responseID; id != ""; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if visited[id] {
			return nil, nil
		}
		visited[id] = true
		if cached := s.lookup(ctx, id); cached != nil && cached.complete {
			if len(turns) == 0 {
				return cached, nil
			}
			base = append(slices.Clone(cached.input), cached.output...)
			if cached.sessionID != "" {
				sessionID = cached.sessionID
			}
			break
		}
		if s.load == nil {
			return metadata, nil
		}
		requestBody, responseBody, found, err := s.load(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("restore Responses history: %w", err)
		}
		if !found {
			return metadata, nil
		}
		recordID, previous, record := decodeResponseSessionRecord(requestBody, responseBody)
		if record == nil || recordID != id {
			return nil, nil
		}
		turns = append(turns, turn{record})
		id = previous
	}
	// Build once from the oldest known complete ancestor. Cache admission is optional.
	for i, turn := range slices.Backward(turns) {
		base = append(base, turn.record.input...)
		if i > 0 {
			base = append(base, turn.record.output...)
		}
	}
	record := turns[0].record
	record.complete = true
	if metadata != nil {
		record.origin = metadata.origin
		record.affinitySeed = metadata.affinitySeed
		record.pendingVideo = metadata.pendingVideo
		if metadata.sessionID != "" {
			sessionID = metadata.sessionID
		}
	}
	record.input = base
	record.sessionID = sessionID
	record.size = rawResponseSessionValuesSize(record.input) + rawResponseSessionValuesSize(record.output)
	s.cacheRecord(ctx, responseID, record)
	return record, nil
}

func encodePreparedResponsesBody(original []byte, payload map[string]json.RawMessage, changed bool) []byte {
	if !changed {
		return original
	}

	encoded, err := responses.MarshalWireJSON(payload)
	if err != nil {
		return original
	}
	return encoded
}

// decodeResponseSessionRecord does not impose a cache-size limit on usable history.
func decodeResponseSessionRecord(requestBody, responseBody []byte) (string, string, *responsesSessionRecord) {
	var request map[string]json.RawMessage
	var response struct {
		ID     string            `json:"id"`
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
	}
	if json.Unmarshal(requestBody, &request) != nil || request == nil || json.Unmarshal(responseBody, &response) != nil || response.ID == "" {
		return "", "", nil
	}
	//nolint:misspell
	if response.Status == "failed" || response.Status == "cancelled" || response.Status == "canceled" || !responses.ValidHistoryTools(response.Output) {
		return "", "", nil
	}
	input := responseSessionInputItems(request["input"])
	if value := bytes.TrimSpace(request["input"]); len(value) > 0 && !bytes.Equal(value, []byte("null")) && input == nil {
		return "", "", nil
	}
	previous := responseSessionString(request["previous_response_id"])
	if value := bytes.TrimSpace(request["previous_response_id"]); len(value) > 0 && !bytes.Equal(value, []byte("null")) {
		var id string
		if json.Unmarshal(value, &id) != nil {
			return "", "", nil
		}
	}
	return response.ID, previous, &responsesSessionRecord{input: input, output: response.Output, size: rawResponseSessionValuesSize(input) + rawResponseSessionValuesSize(response.Output)}
}

func (s *responsesSessionStore) record(ctx context.Context, requestBody, responseBody []byte) {
	s.recordCompletion(ctx, requestBody, responseBody, false, nil)
}

func (s *responsesSessionStore) recordCompletion(ctx context.Context, requestBody, responseBody []byte, pendingVideo bool, turn *responsesContinuation) {
	if s.save != nil {
		s.save(ctx, requestBody, responseBody)
	}
	if !json.Valid(requestBody) || !json.Valid(responseBody) {
		return
	}
	id := gjson.GetBytes(responseBody, "id").String()
	status := gjson.GetBytes(responseBody, "status").String()
	if id == "" || status == "failed" || status == "cancelled" || status == "canceled" {
		return
	}
	record := &responsesSessionRecord{}
	if len(responseBody) <= responsesSessionMaxResponse && len(responsesRawField(requestBody, "input")) <= responsesSessionMaxResponse+2 {
		previous, decoded := turn.sessionRecord(requestBody, responseBody)
		if decoded != nil {
			if previous == "" {
				record = decoded
				record.complete = true
			} else if parent := s.lookup(ctx, previous); parent != nil && parent.complete && parent.size+decoded.size <= responsesSessionMaxResponse {
				// These arrays contain immutable, independently owned JSON items.
				// A new response ID must retain this turn too when disk storage is off.
				items := make([]json.RawMessage, 0, len(parent.input)+len(parent.output)+len(decoded.input))
				items = append(items, parent.input...)
				items = append(items, parent.output...)
				decoded.input = append(items, decoded.input...)
				decoded.size += parent.size
				decoded.complete = true
				record = decoded
			}
		}
	}
	if attempt := shared.GetResponsesAttempt(ctx); attempt != nil {
		record.origin = attempt.Origin()
		record.affinitySeed = attempt.AffinitySeed
	}
	record.pendingVideo = pendingVideo || responses.PendingClientVideo(responseBody)
	record.sessionID, _ = shared.GetSessionID(ctx)
	s.cacheRecord(ctx, id, record)
}

// The lane and HTTP cache have independent lifetimes, but their JSON items
// are immutable. Never substitute provider output for a rewritten delivery.
func (c *responsesContinuation) sessionRecord(requestBody, responseBody []byte) (string, *responsesSessionRecord) {
	if c == nil || c.lane == nil || c.input == nil || len(requestBody) != len(c.effective) || &requestBody[0] != &c.effective[0] {
		_, previous, record := decodeResponseSessionRecord(requestBody, responseBody)
		return previous, record
	}
	input := c.input
	if c.complete && c.parent != nil {
		// Only the verified full replay has a prefix. A native delta must
		// instead refer to the independently cached HTTP parent by ID.
		input = append(c.parent.Items(), input...)
	}
	output := c.capture.sharedOutput
	raw := responsesRawField(responseBody, "output")
	if !matchesResponseOutput(raw, output) {
		output = nil
		if json.Unmarshal(raw, &output) != nil || !responses.ValidHistoryTools(output) {
			return "", nil
		}
	}
	return responsePreviousID(requestBody), &responsesSessionRecord{
		input: input, output: output, size: rawResponseSessionValuesSize(input) + rawResponseSessionValuesSize(output),
	}
}

func matchesResponseOutput(raw []byte, items []json.RawMessage) bool {
	if items == nil || len(raw) == 0 || raw[0] != '[' {
		return false
	}
	d := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if _, err := d.ReadToken(); err != nil {
		return false
	}
	for _, item := range items {
		value, err := d.ReadValue()
		if err != nil || !bytes.Equal(item, value) {
			return false
		}
	}
	return d.PeekKind() == ']'
}

// 取消生成后仍须保存客户端已收到的完整输出项，取消信号不应取消这次短暂的历史写入。
func (s *responsesSessionStore) recordDetached(ctx context.Context, requestBody, responseBody []byte, turn *responsesContinuation) {
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.recordCompletion(persistCtx, requestBody, responseBody, false, turn)
}

func (s *responsesSessionStore) cacheRecord(ctx context.Context, id string, record *responsesSessionRecord) {
	scope, ok := shared.GetSessionScope(ctx)
	if !ok || strings.TrimSpace(scope) == "" {
		return
	}
	now := time.Now()
	key := responsesSessionKey{scope: scope, responseID: id}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(now)
	if previous := s.byResponse[key]; previous != nil {
		s.totalBytes -= previous.size
	}
	copy := *record
	if copy.size > responsesSessionMaxResponse {
		copy.input, copy.output, copy.size, copy.complete = nil, nil, 0, false
	}
	copy.updatedAt = now
	s.byResponse[key] = &copy
	s.totalBytes += copy.size
	for s.totalBytes > responsesSessionMaxBytes {
		var oldest *responsesSessionRecord
		for _, item := range s.byResponse {
			if item.size > 0 && (oldest == nil || item.updatedAt.Before(oldest.updatedAt)) {
				oldest = item
			}
		}
		if oldest == nil {
			break
		}
		s.totalBytes -= oldest.size
		oldest.input, oldest.output, oldest.size, oldest.complete = nil, nil, 0, false
	}
	for len(s.byResponse) > responsesSessionMaxRecords {
		if !s.evictOldestLocked() {
			s.totalBytes = 0
			break
		}
	}
}

func (s *responsesSessionStore) lookup(ctx context.Context, responseID string) *responsesSessionRecord {
	now := time.Now()
	scope, ok := shared.GetSessionScope(ctx)
	if !ok || strings.TrimSpace(scope) == "" {
		return nil
	}
	key := responsesSessionKey{scope: scope, responseID: responseID}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(now)
	record := s.byResponse[key]
	if record == nil {
		return nil
	}

	// Cached item bytes are immutable. Callers allocate their own slice
	// before appending, so even a metadata lookup does not copy a large image.
	result := *record
	return &result
}

func (s *responsesSessionStore) evictExpiredLocked(now time.Time) {
	for key, record := range s.byResponse {
		if record == nil || now.Sub(record.updatedAt) > responsesSessionTTL {
			if record != nil {
				s.totalBytes -= record.size
			}
			delete(s.byResponse, key)
		}
	}
}

func (s *responsesSessionStore) evictOldestLocked() bool {
	var oldestKey responsesSessionKey
	var oldest time.Time
	found := false
	for key, record := range s.byResponse {
		if record == nil {
			oldestKey = key
			found = true
			break
		}
		if !found || record.updatedAt.Before(oldest) {
			oldestKey = key
			oldest = record.updatedAt
			found = true
		}
	}
	if !found {
		return false
	}
	if record := s.byResponse[oldestKey]; record != nil {
		s.totalBytes -= record.size
	}
	delete(s.byResponse, oldestKey)
	return true
}

func (s *responsesSessionStore) wrapStream(
	ctx context.Context,
	requestBody []byte,
	stream streams.Stream[*httpclient.StreamEvent],
	continuations ...*responsesContinuation,
) streams.Stream[*httpclient.StreamEvent] {
	responseHeaders := httpclient.GetResponseHeaders(stream)
	wrapped := new(responsesSessionStream)
	wrapped.ctx = ctx
	wrapped.webSocket = shared.IsResponsesWebSocket(ctx)
	wrapped.store = s
	wrapped.requestBody = requestBody
	if len(continuations) > 0 {
		wrapped.continuation = continuations[0]
	}
	wrapped.inner = stream
	wrapped.source = stream
	if origin, ok := stream.(*responsesOriginStream); ok {
		wrapped.source = origin.Stream
	}

	return httpclient.WithResponseHeaders(wrapped, responseHeaders)
}

type responsesSessionStream struct {
	continuation *responsesContinuation
	ctx          context.Context
	store        *responsesSessionStore
	requestBody  []byte
	inner        streams.Stream[*httpclient.StreamEvent]
	source       streams.Stream[*httpclient.StreamEvent]
	current      *httpclient.StreamEvent
	pendingWS    []byte
	finishWS     sync.Once
	output       responses.HistoryOutput
	chunksBytes  int
	terminal     streamTerminalState
	webSocket    bool
	overflow     bool
}

func (s *responsesSessionStream) AcknowledgeDelivery() {
	if observer, ok := s.source.(streams.DeliveryAcknowledger); ok {
		observer.AcknowledgeDelivery()
		if !observer.DeliveryAcknowledged() {
			return
		}
	}
	s.finishWebSocketHistory(true)
}

func (s *responsesSessionStream) DeliveryAcknowledged() bool {
	observer, ok := s.source.(streams.DeliveryAcknowledger)
	return ok && observer.DeliveryAcknowledged()
}

func (s *responsesSessionStream) WaitForFinalization() {
	if waiter, ok := s.source.(streams.FinalizationWaiter); ok {
		waiter.WaitForFinalization()
	}
}

func (s *responsesSessionStream) Deliver(ctx context.Context, write func() (bool, error)) error {
	if boundary, ok := s.source.(streams.DeliveryBoundary); ok {
		if !s.webSocket || s.terminal != streamTerminalCompleted {
			return boundary.Deliver(ctx, write)
		}
		terminal, err := deliverAndTrack(write, func(write func() (bool, error)) error {
			return boundary.Deliver(ctx, write)
		})
		s.finishWebSocketHistory(err == nil && terminal)
		return err
	}
	terminal, err := write()
	if err == nil && terminal {
		s.AcknowledgeDelivery()
	} else if s.terminal == streamTerminalCompleted {
		s.finishWebSocketHistory(false)
	}
	return err
}

func (s *responsesSessionStream) ExpectedStreamChoices() int {
	choices, ok := s.source.(interface{ ExpectedStreamChoices() int })
	if !ok {
		return 0
	}
	return choices.ExpectedStreamChoices()
}

func (s *responsesSessionStream) Next() bool {
	if !s.inner.Next() {
		s.current = nil
		return false
	}

	s.current = s.inner.Current()
	if s.current == nil || s.terminal != streamTerminalNone || s.overflow && !s.webSocket {
		return true
	}
	s.terminal = classifyStreamTerminalEvent(s.current)
	// Lane confirmation is independent of the HTTP copy's size and eligibility.
	if s.store == nil || s.requestBody == nil || s.overflow {
		return true
	}
	s.chunksBytes += len(s.current.Type) + len(s.current.LastEventID) + len(s.current.Data)
	if s.chunksBytes > responsesSessionMaxResponse {
		s.output = responses.HistoryOutput{}
		s.overflow = true
		return true
	}
	if s.terminal == streamTerminalNone {
		kind := s.current.Type
		if kind == "" {
			kind = gjson.GetBytes(s.current.Data, "type").String()
		}
		s.output.Observe(kind, s.current.Data, func(int) bool { return true })
		return true
	}
	kind := gjson.GetBytes(s.current.Data, "type").String()
	if kind == "" {
		kind = s.current.Type
	}
	if (kind == "response.completed" || kind == "response.done") && s.terminal == streamTerminalCompleted {
		var terminal []byte
		origin, owned := s.inner.(*responsesOriginStream)
		if owned {
			terminal = origin.completed
		} else {
			terminal = responsesRawField(s.current.Data, "response")
		}
		if id, status := completedResponsesID(terminal); id != "" {
			if body, ok := completeResponsesHistory(&s.output, terminal, status); ok && gjson.GetBytes(body, "output.#").Int() > 0 {
				if s.webSocket {
					if !owned && &body[0] == &terminal[0] {
						body = bytes.Clone(body)
					}
					s.pendingWS = body
				} else {
					s.recordDelivered(s.ctx, body)
				}
			}
		}
	}
	s.output = responses.HistoryOutput{}
	return true
}

func (s *responsesSessionStream) Current() *httpclient.StreamEvent { return s.current }

func (s *responsesSessionStream) Err() error { return s.inner.Err() }

func (s *responsesSessionStream) Close() error {
	s.finishWebSocketHistory(false)
	if s.webSocket && s.continuation != nil {
		defer s.continuation.releaseRetention()
		defer s.continuation.releaseCapture()
	}
	s.output = responses.HistoryOutput{}
	return s.inner.Close()
}

// Claim the normal terminal exactly once. A failed write disarms later direct
// acknowledgements, but a synthetic interruption can still claim the turn.
// The lane may have only an ID and no independently persistable HTTP body.
func (s *responsesSessionStream) finishWebSocketHistory(delivered bool) {
	if !s.webSocket || s.terminal != streamTerminalCompleted {
		return
	}
	var body []byte
	var commit bool
	s.finishWS.Do(func() {
		body, s.pendingWS = s.pendingWS, nil
		commit = delivered
	})
	if !commit {
		return
	}
	if s.continuation != nil && !s.continuation.accept(s.ctx) {
		return
	}
	if body == nil {
		return
	}
	ctx, cancel := xcontext.DetachWithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	s.recordDelivered(ctx, body)
}

func (s *responsesSessionStream) recordDelivered(ctx context.Context, body []byte) {
	if s.continuation != nil {
		s.continuation.recordDelivered(ctx, s.store, s.requestBody, body)
		return
	}
	s.store.record(ctx, s.requestBody, body)
}

// ReadValue borrows the bytes.Buffer contents. Do not retain a field in either
// history cache: that would pin the entire envelope beyond its byte budget.
func responsesRawField(body []byte, field string) []byte {
	d := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if token, err := d.ReadToken(); err != nil || token.Kind() != '{' {
		return nil
	}
	for d.PeekKind() != '}' {
		name, err := d.ReadToken()
		if err != nil {
			return nil
		}
		if name.String() == field {
			value, err := d.ReadValue()
			if err != nil {
				return nil
			}
			return value
		}
		if err := d.SkipValue(); err != nil {
			return nil
		}
	}
	return nil
}

func rawResponseSessionValuesSize(values []json.RawMessage) int {
	total := 0
	for _, value := range values {
		total += len(value)
	}
	return total
}

func responseSessionID(sessionID string) string {
	if sessionID != "" {
		return sessionID
	}
	return "responses-" + uuid.NewString()
}

func responseSessionString(value json.RawMessage) string {
	var result string
	_ = json.Unmarshal(value, &result)
	return result
}

func responseSessionInputItems(value json.RawMessage) []json.RawMessage {
	if len(value) == 0 || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return nil
	}

	var items []json.RawMessage
	if json.Unmarshal(value, &items) == nil {
		// Unmarshal has already copied each RawMessage into its own allocation.
		return items
	}

	var text string
	if json.Unmarshal(value, &text) != nil {
		return nil
	}
	item, err := responses.MarshalWireJSON(map[string]any{
		"type":    "message",
		"role":    "user",
		"content": text,
	})
	if err != nil {
		return nil
	}
	return []json.RawMessage{item}
}

func normalizeResponseSessionInput(value json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if !bytes.Contains(value, []byte(`"status"`)) && !bytes.Contains(value, []byte(`\`)) {
		return value, false
	}
	if json.Unmarshal(value, &items) != nil {
		return value, false
	}

	normalized, changed := normalizeResponseSessionItems(items)
	if !changed {
		return value, false
	}

	encoded, err := responses.MarshalWireJSON(normalized)
	if err != nil {
		return value, false
	}
	return encoded, true
}

func normalizeResponseSessionItems(items []json.RawMessage) ([]json.RawMessage, bool) {
	normalized := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		encoded, itemChanged := responses.NormalizeHistoryItem(item)
		normalized = append(normalized, encoded)
		changed = changed || itemChanged
	}
	return normalized, changed
}
