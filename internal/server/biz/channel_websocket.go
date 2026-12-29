package biz

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"golang.org/x/sync/singleflight"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

// ChannelWebSocketEvidence is safe to expose to channel administrators.
type ChannelWebSocketEvidence = objects.ChannelWebSocketEvidence

type WebSocketScope struct {
	ChannelID     int
	Profile       string
	Model         string
	EndpointRef   string
	CredentialRef string
}

type wsSample struct {
	wsProtocolEvidence

	dial wsDialProtection

	started       time.Time
	executionID   int
	decisiveAt    time.Time
	decisiveID    int
	rateLimited   ChannelWebSocketEvidence
	rateLimitedID int
	mappedModel   string
	mappedModels  []string
	nextModel     int
}

type wsEvidenceCache struct {
	mu      sync.Mutex
	entries map[WebSocketScope]wsSample
	probes  singleflight.Group
	trials  map[WebSocketScope]*wsDialToken
	gates   map[string]*wsProbeGate
}

type wsProbeGate struct {
	slot  chan struct{}
	users int
}

func (s *ChannelService) RunWebSocketProbe(ctx context.Context, ch *Channel, model string, run func() (*ChannelWebSocketEvidence, error)) (*ChannelWebSocketEvidence, error) {
	cache := &s.wsEvidence
	key := strconv.Itoa(ch.ID) + "\x00" + ch.wsProfile + "\x00" + model
	done := cache.probes.DoChan(key, func() (any, error) { return run() })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		if result.Err != nil {
			return nil, result.Err
		}
		evidence, ok := result.Val.(*ChannelWebSocketEvidence)
		if !ok {
			return nil, fmt.Errorf("unexpected WebSocket probe result %T", result.Val)
		}
		return evidence, nil
	}
}

// AcquireWebSocketProbe limits only explicit tests, by the final selected upstream host.
func (s *ChannelService) AcquireWebSocketProbe(ctx context.Context, endpoint string) (func(), error) {
	target, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	site := strings.ToLower(target.Host)
	cache := &s.wsEvidence
	cache.mu.Lock()
	if cache.gates == nil {
		cache.gates = make(map[string]*wsProbeGate)
	}
	gate := cache.gates[site]
	if gate == nil {
		gate = &wsProbeGate{slot: make(chan struct{}, 1)}
		cache.gates[site] = gate
	}
	gate.users++
	cache.mu.Unlock()
	drop := func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		gate.users--
		if gate.users == 0 {
			delete(cache.gates, site)
		}
	}
	select {
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case gate.slot <- struct{}{}:
		return func() { <-gate.slot; drop() }, nil
	}
}

// Compute once when loading a channel. Enabling the transport alone must not
// invalidate a probe performed before the operator enabled it.
func websocketProfile(c *Channel) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode(c.Type)
	_ = enc.Encode(c.BaseURL)
	_ = enc.Encode(c.Credentials) // #nosec G117 -- The encoder writes only to the configuration hash.
	_ = enc.Encode(c.DisabledAPIKeys)
	if s := c.Settings; s != nil {
		_ = enc.Encode(s.Proxy) // #nosec G117 -- The encoder writes only to the configuration hash.
		_ = enc.Encode(s.UpstreamAddresses)
		_ = enc.Encode(s.HeaderOverrideOperations)
		_ = enc.Encode(s.OverrideHeaders)
		_ = enc.Encode(s.BodyOverrideOperations)
		_ = enc.Encode(s.OverrideParameters)
	}
	// Before WS is enabled the probe uses the HTTP Responses URL with an
	// upgrade. Saving the identical derived WS endpoint must reuse that scope.
	for _, format := range []string{"openai/responses-ws", "openai/responses"} {
		if backend, ok := c.Outbounds[format].(interface{ ResponsesURL() string }); ok {
			address := backend.ResponsesURL()
			if u, err := url.Parse(address); err == nil {
				u.Scheme = strings.Replace(u.Scheme, "ws", "http", 1)
				address = u.String()
			}
			_ = enc.Encode(address)
			break
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *ChannelService) WebSocketTestChannel(ctx context.Context, channelID int) (*Channel, error) {
	return authz.RunAsHost(ctx, s.entFromContext(ctx), "read configured channel for websocket verification", func(ctx context.Context) (*Channel, error) {
		return s.GetChannel(ctx, channelID)
	})
}

func (c *Channel) WebSocketProfile() string { return c.wsProfile }

func (s *ChannelService) WebSocketDecision(key WebSocketScope) (reason string, handshakeTimeout time.Duration) {
	s.wsEvidence.mu.Lock()
	defer s.wsEvidence.mu.Unlock()
	return s.wsEvidence.entries[key].decision()
}

// WebSocketTrafficDecision nominates WS without reserving a dial token: a
// healthy pooled connection must remain usable while new dials are protected.
func (s *ChannelService) WebSocketTrafficDecision(key WebSocketScope) (string, time.Duration) {
	reason, budget := s.WebSocketDecision(key)
	if reason == "websocket_unverified" {
		reason = ""
	}
	return reason, budget
}

func (v wsSample) decision() (reason string, handshakeTimeout time.Duration) {
	budget := cmp.Or(v.dial.budget, 3*time.Second)
	if v.ExpiresAt == nil || !time.Now().Before(*v.ExpiresAt) {
		return "websocket_unverified", budget
	}
	switch v.protocol {
	case "verified":
		return "", budget
	case "upgrade_rejected":
		return "websocket_temporarily_unavailable", budget
	default:
		return "websocket_unverified", budget
	}
}

func (s *ChannelService) LatestWebSocketEvidence(ch *Channel, model string) ChannelWebSocketEvidence {
	s.wsEvidence.mu.Lock()
	defer s.wsEvidence.mu.Unlock()
	var latest wsSample
	latest.State, latest.Model = "unknown", model
	for key, sample := range s.wsEvidence.entries {
		if key.ChannelID == ch.ID && key.Profile == ch.wsProfile && (key.Model == model || sample.hasMappedModel(model)) &&
			(sample.started.After(latest.started) || sample.started.Equal(latest.started) && sample.executionID > latest.executionID) {
			latest = sample
		}
	}
	return latest.publicEvidence(time.Now())
}

// LoadWebSocketEvidence is only used by the management read/probe. Live routing
// never queries the database. Old executions without scoped evidence stay unknown.
func (s *ChannelService) LoadWebSocketEvidence(ctx context.Context, ch *Channel, model string) (ChannelWebSocketEvidence, error) {
	result := s.LatestWebSocketEvidence(ch, model)
	if result.CheckedAt != nil && (!preservesWebSocketVerification(result.Source, result.Stage, result.Reason) || result.ExpiresAt == nil) {
		return result, nil
	}
	db := s.entFromContext(ctx)
	var mappedModel string
	var decisive *ent.RequestExecution
	row, err := authz.RunAsHost(ctx, db, "channel websocket evidence", func(ctx context.Context) (*ent.RequestExecution, error) {
		query := db.RequestExecution.Query().Where(requestexecution.ChannelIDEQ(ch.ID),
			func(q *sql.Selector) {
				c := q.C(requestexecution.FieldSelection)
				q.Where(sqljson.ValueEQ(c, ch.wsProfile, sqljson.Path("ws_profile")))
				q.Where(sqljson.HasKey(c, sqljson.Path("ws_evidence")))
			}).Select(requestexecution.FieldID, requestexecution.FieldSelection, requestexecution.FieldCreatedAt, requestexecution.FieldModelID).
			Order(ent.Desc(requestexecution.FieldCreatedAt), ent.Desc(requestexecution.FieldID))
		// An execution can start before the six-hour verification window and
		// finish inside it. Its last update bounds when evidence was recorded.
		cutoff := time.Now().UTC().Add(-6 * time.Hour)
		entry, err := query.Clone().Where(requestexecution.UpdatedAtGTE(cutoff), func(q *sql.Selector) {
			q.Where(sql.Or(sql.EQ(q.C(requestexecution.FieldModelID), model), sqljson.ValueEQ(q.C(requestexecution.FieldSelection), model, sqljson.Path("ws_evidence", "model"))))
		}).First(ctx)
		if err != nil {
			return nil, err
		}
		sel := entry.Selection
		if sel == nil || sel.WebSocketEvidence == nil || sel.WebSocketEvidence.Model == "" || sel.WebSocketEndpoint == "" || sel.WebSocketIdentity == "" {
			return entry, nil
		}
		mappedModel = entry.ModelID
		// Entry aliases only locate the actual route. All aliases share its
		// capability history, including failures observed through another alias.
		scope := query.Where(func(q *sql.Selector) {
			c := q.C(requestexecution.FieldSelection)
			q.Where(sqljson.ValueEQ(c, sel.WebSocketEndpoint, sqljson.Path("ws_endpoint")))
			q.Where(sqljson.ValueEQ(c, sel.WebSocketIdentity, sqljson.Path("ws_identity")))
			q.Where(sql.P(func(b *sql.Builder) {
				b.WriteString("COALESCE(").Join(sql.Or(
					sqljson.ValueEQ(c, sel.WebSocketEvidence.Model, sqljson.Path("ws_evidence", "model")),
					sqljson.ValueEQ(c, "", sqljson.Path("ws_evidence", "model")),
					sql.Not(sqljson.HasKey(c, sqljson.Path("ws_evidence", "model"))),
				)).WriteString(", TRUE)")
			}))
		})
		latest, err := scope.Clone().Where(requestexecution.CreatedAtGTE(entry.CreatedAt)).First(ctx)
		if err != nil {
			return nil, err
		}
		evidence := latest.Selection.WebSocketEvidence
		if evidence == nil || !preservesWebSocketVerification(evidence.Source, evidence.Stage, evidence.Reason) {
			return latest, nil
		}
		// Fetch one decisive result rather than scanning every accepted or
		// session-local outcome. Missing evidence fields are barriers, not skips.
		barriers := scope.Where(func(q *sql.Selector) {
			q.Where(sql.Or(sql.LT(q.C(requestexecution.FieldCreatedAt), latest.CreatedAt),
				sql.And(sql.EQ(q.C(requestexecution.FieldCreatedAt), latest.CreatedAt), sql.LT(q.C(requestexecution.FieldID), latest.ID))))
			q.Where(webSocketVerificationBarrier(q.C(requestexecution.FieldSelection)))
		})
		previous, err := barriers.Clone().Where(requestexecution.UpdatedAtGTE(cutoff)).First(ctx)
		if ent.IsNotFound(err) {
			return latest, nil
		}
		if err != nil {
			return nil, err
		}
		if previous.CreatedAt.Before(cutoff) {
			// A later, shorter request may already have expired before the
			// long one completed. Its rejection must still block older proof.
			previous, err = barriers.Where(requestexecution.CreatedAtGTE(previous.CreatedAt)).First(ctx)
			if err != nil {
				return nil, err
			}
		}
		decisive = previous
		return latest, nil
	})
	if ent.IsNotFound(err) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	sel := row.Selection
	if sel == nil || sel.WebSocketEvidence == nil || sel.WebSocketEvidence.Model == "" || sel.WebSocketIdentity == "" || sel.WebSocketEndpoint == "" {
		return ChannelWebSocketEvidence{State: "unknown", Model: model}, nil
	}
	stored := *sel.WebSocketEvidence
	if stored.Stage == "handshake" && stored.Reason == "connection_failed" && stored.StatusCode == http.StatusBadRequest {
		stored.Reason = "handshake_bad_request"
	}
	key := WebSocketScope{ChannelID: ch.ID, Profile: ch.wsProfile, Model: stored.Model, EndpointRef: sel.WebSocketEndpoint, CredentialRef: sel.WebSocketIdentity}
	s.wsEvidence.mu.Lock()
	previous := s.wsEvidence.entries[key]
	previous.observeMappedModel(mappedModel)
	if decisive != nil {
		conclusion := ChannelWebSocketEvidence{State: "unknown", Model: stored.Model}
		if decisive.Selection != nil && decisive.Selection.WebSocketEvidence != nil {
			conclusion = *decisive.Selection.WebSocketEvidence
		}
		if conclusion.Model != stored.Model {
			conclusion.State, conclusion.Reason, conclusion.Model = "unknown", "", stored.Model
		}
		previous.applyEvidence(conclusion, decisive.CreatedAt, decisive.ID)
	}
	previous.applyEvidence(stored, row.CreatedAt, row.ID)
	s.wsEvidence.put(key, previous)
	s.wsEvidence.mu.Unlock()
	return s.LatestWebSocketEvidence(ch, model), nil
}

// RecordWebSocketObservation orders decisive conclusions independently of the
// latest transient sample, so concurrent socket failures cannot hide protocol proof.
func (s *ChannelService) RecordWebSocketObservation(key WebSocketScope, mappedModel, endpoint, credential, source string, started time.Time, executionID int, observation httpclient.WebSocketObservation) ChannelWebSocketEvidence {
	now := time.Now()
	state, ttl := "unknown", 30*time.Second
	switch observation.Reason {
	case "verified":
		state, ttl = "verified", 6*time.Hour
	case "accepted", "empty_output":
		state = "handshake_only"
	case "upgrade_rejected":
		state, ttl = "unavailable", 10*time.Minute
	case "auth_error", "rate_limited":
		state = "unknown"
	}
	ttl = max(ttl, observation.RetryAfter)
	expiry := now.Add(ttl)
	safeURL, err := url.Parse(endpoint)
	display := ""
	if err == nil && safeURL.Host != "" {
		display = safeURL.Host + safeURL.EscapedPath()
	}
	evidence := ChannelWebSocketEvidence{State: state, Stage: observation.Stage, Reason: observation.Reason, Source: source, Model: key.Model, Endpoint: display, Credential: credential, CheckedAt: &now, ExpiresAt: &expiry, StatusCode: observation.Status}
	cache := &s.wsEvidence
	cache.mu.Lock()
	defer cache.mu.Unlock()
	previous := cache.entries[key]
	previous.observeMappedModel(mappedModel)
	previous.applyEvidence(evidence, started, executionID)
	if observation.Reason == "verified" && observation.Handshake > 0 {
		previous.dial.handshakes[previous.dial.next] = observation.Handshake
		previous.dial.next = (previous.dial.next + 1) % len(previous.dial.handshakes)
		previous.dial.countHandshake = min(previous.dial.countHandshake+1, len(previous.dial.handshakes))
		sorted := previous.dial.handshakes
		slices.Sort(sorted[:previous.dial.countHandshake])
		p95 := sorted[(previous.dial.countHandshake*95+99)/100-1]
		previous.dial.budget = min(5*time.Second, max(2*time.Second, 4*p95))
	}
	cache.put(key, previous)
	return evidence
}

const maxWebSocketMappedModels = 32

func (v *wsSample) hasMappedModel(model string) bool {
	return v.mappedModel == model || slices.Contains(v.mappedModels, model)
}

func (v *wsSample) observeMappedModel(model string) bool {
	if model == "" || v.mappedModel == model {
		return false
	}
	if v.mappedModel == "" {
		v.mappedModel = model
		return true
	}
	// Allocate only when a second alias actually shares this identity. The
	// common single-model observation keeps its existing constant-time path.
	if v.mappedModels == nil {
		v.mappedModels = make([]string, 2, maxWebSocketMappedModels)
		v.mappedModels[0], v.mappedModels[1] = v.mappedModel, model
	} else if !slices.Contains(v.mappedModels, model) {
		if len(v.mappedModels) < maxWebSocketMappedModels {
			v.mappedModels = append(v.mappedModels, model)
		} else {
			v.mappedModels[v.nextModel] = model
			v.nextModel = (v.nextModel + 1) % maxWebSocketMappedModels
		}
	}
	v.mappedModel = model
	return true
}

var webSocketVerificationPreservations = [...]struct{ source, stage, reason string }{
	{"", "", "accepted"},
	{"", "model", "empty_output"},
	{"", "model", "auth_error"},
	{"", "model", "rate_limited"},
	{"", "handshake", "auth_error"},
	{"", "handshake", "rate_limited"},
	{"", "handshake", "connection_failed"},
	{"", "handshake", "handshake_bad_request"},
	{"", "handshake", "timeout"},
	{"", "handshake", "network_error"},
	{"", "handshake", "bad_request"},
	{"", "handshake", "other"},
	{"", "handshake", "canceled"},
	{"", "write", "connection_failed"},
	{"", "write", "connection_closed"},
	{"", "write", "no_available_account"},
	{"", "stream", "connection_failed"},
	{"", "stream", "connection_closed"},
	{"", "model", "connection_failed"},
	{"", "model", "connection_closed"},
	{"", "model", "no_available_account"},
	{"", "model", "model_failed"},
	{"", "stream", "no_available_account"},
	{"", "stream", "response_timeout"},
}

func preservesWebSocketVerification(source, stage, reason string) bool {
	if source == "" || stage == "" {
		return false
	}
	for _, rule := range webSocketVerificationPreservations {
		if reason == rule.reason && (rule.source == "" || source == rule.source) && (rule.stage == "" || stage == rule.stage) {
			return true
		}
	}
	return false
}

func webSocketVerificationBarrier(column string) *sql.Predicate {
	rules := make([]*sql.Predicate, 0, len(webSocketVerificationPreservations))
	for _, rule := range webSocketVerificationPreservations {
		fields := []*sql.Predicate{sqljson.ValueEQ(column, rule.reason, sqljson.Path("ws_evidence", "reason"))}
		if rule.source != "" {
			fields = append(fields, sqljson.ValueEQ(column, rule.source, sqljson.Path("ws_evidence", "source")))
		}
		if rule.stage != "" {
			fields = append(fields, sqljson.ValueEQ(column, rule.stage, sqljson.Path("ws_evidence", "stage")))
		}
		rules = append(rules, sql.And(fields...))
	}
	return sql.P(func(b *sql.Builder) {
		b.WriteString("NOT COALESCE(").Join(sql.And(
			sqljson.ValueNEQ(column, "", sqljson.Path("ws_evidence", "model")),
			sqljson.ValueNEQ(column, "", sqljson.Path("ws_evidence", "source")),
			sqljson.ValueNEQ(column, "", sqljson.Path("ws_evidence", "stage")), sql.Or(rules...),
		)).WriteString(", FALSE)")
	})
}

func (cache *wsEvidenceCache) put(key WebSocketScope, sample wsSample) {
	if cache.entries == nil {
		cache.entries = make(map[WebSocketScope]wsSample)
	}
	if _, found := cache.entries[key]; !found && len(cache.entries) >= 1024 {
		var oldest WebSocketScope
		var at time.Time
		for k, v := range cache.entries {
			if at.IsZero() || v.started.Before(at) {
				oldest, at = k, v.started
			}
		}
		delete(cache.entries, oldest)
	}
	cache.entries[key] = sample
}

// WebSocketHTTPAllowed accounts for explicit WS-only legacy endpoints/model
// policies. A channel with both saved transport variants can choose automatically.
func (c *Channel) WebSocketHTTPAllowed(entries []ChannelModelEntry, requested string) bool {
	if c.Settings != nil && slices.Contains(c.Settings.DisabledEndpoints, "openai/responses") {
		return false
	}
	if forced := ForcedAPIFormatsForCandidate(c, entries, requested); len(forced) > 0 {
		return slices.Contains(forced, "openai/responses")
	}
	return c.wsAutoHTTP
}

func channelHasWSHTTP(c *Channel) bool {
	var ws, http bool
	for _, ep := range NormalizeEndpoints(c.Endpoints, c.BaseURL) {
		switch ep.APIFormat {
		case "openai/responses":
			http = true
		case "openai/responses-ws":
			ws = true
		}
	}
	if ws && !http {
		return false
	}
	for _, ep := range c.ResolveEndpoints() {
		if ep.APIFormat == "openai/responses" {
			return true
		}
	}
	return false
}

func SafeWebSocketCredential(remark, hint string) string {
	return cmp.Or(strings.TrimSpace(remark), hint)
}
