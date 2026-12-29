package biz

import (
	"context"
	"encoding/json"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/llm/httpclient"
)

func validWebSocketRateLimit(evidence ChannelWebSocketEvidence, now time.Time) bool {
	return evidence.Reason == "rate_limited" && evidence.Model != "" &&
		(evidence.Source == "traffic" || evidence.Source == "probe") &&
		(evidence.Stage == "handshake" || evidence.Stage == "model") &&
		evidence.CheckedAt != nil && !evidence.CheckedAt.IsZero() && !evidence.CheckedAt.After(now) &&
		evidence.ExpiresAt != nil && evidence.ExpiresAt.After(*evidence.CheckedAt) && now.Before(*evidence.ExpiresAt)
}

func (v *wsSample) mergeRateLimit(evidence ChannelWebSocketEvidence, id int, now time.Time) {
	if !validWebSocketRateLimit(evidence, now) {
		return
	}
	if !validWebSocketRateLimit(v.rateLimited, now) || evidence.CheckedAt.After(*v.rateLimited.CheckedAt) ||
		evidence.CheckedAt.Equal(*v.rateLimited.CheckedAt) && id >= v.rateLimitedID {
		v.rateLimited, v.rateLimitedID = evidence, id
	}
}

func (cache *wsEvidenceCache) probeRateLimit(ch *Channel, model string, now time.Time) *ChannelWebSocketEvidence {
	var current *ChannelWebSocketEvidence
	for key, sample := range cache.entries {
		if key.ChannelID == ch.ID && key.Profile == ch.wsProfile && key.EndpointRef != "" && key.CredentialRef != "" &&
			(key.Model == model || sample.hasMappedModel(model)) && validWebSocketRateLimit(sample.rateLimited, now) &&
			(current == nil || sample.rateLimited.CheckedAt.After(*current.CheckedAt)) {
			evidence := sample.rateLimited
			current = &evidence
		}
	}
	return current
}

// LoadWebSocketProbeRateLimit is deliberately separate from protocol evidence:
// only an explicit single-credential probe needs this account refusal lookup.
func (s *ChannelService) LoadWebSocketProbeRateLimit(ctx context.Context, ch *Channel, model string) (*ChannelWebSocketEvidence, error) {
	cache := &s.wsEvidence
	cache.mu.Lock()
	current := cache.probeRateLimit(ch, model, time.Now())
	cache.mu.Unlock()
	if current != nil {
		return current, nil
	}
	db := s.entFromContext(ctx)
	type candidate struct {
		ID        int
		ModelID   string    `sql:"model_id"`
		CreatedAt time.Time `sql:"created_at"`
		Endpoint  string
		Identity  string
		Evidence  []byte
	}
	var selected candidate
	var evidence ChannelWebSocketEvidence
	_, err := authz.RunAsHost(ctx, db, "channel websocket probe rate limit", func(ctx context.Context) (struct{}, error) {
		query := db.RequestExecution.Query().Where(requestexecution.ChannelIDEQ(ch.ID), requestexecution.UpdatedAtGTE(time.Now().UTC().Add(-httpclient.MaxRetryAfterDuration)), func(q *sql.Selector) {
			c := q.C(requestexecution.FieldSelection)
			q.Where(sqljson.ValueEQ(c, ch.wsProfile, sqljson.Path("ws_profile")))
			q.Where(sqljson.ValueEQ(c, "rate_limited", sqljson.Path("ws_evidence", "reason")))
			q.Where(sql.Or(sql.EQ(q.C(requestexecution.FieldModelID), model), sqljson.ValueEQ(c, model, sqljson.Path("ws_evidence", "model"))))
			q.Where(sqljson.ValueNEQ(c, "", sqljson.Path("ws_endpoint")))
			q.Where(sqljson.ValueNEQ(c, "", sqljson.Path("ws_identity")))
		}).Order(requestexecution.ByCreatedAt(sql.OrderDesc()), requestexecution.ByID(sql.OrderDesc()))
		// GC can refresh updated_at on arbitrarily old rows. Page only compact
		// evidence projections, never the full selection/request diagnostics.
		const pageSize = 32
		var before candidate
		now := time.Now()
		for {
			page := query.Clone()
			if before.ID != 0 {
				page.Where(requestexecution.Or(requestexecution.CreatedAtLT(before.CreatedAt),
					requestexecution.And(requestexecution.CreatedAtEQ(before.CreatedAt), requestexecution.IDLT(before.ID))))
			}
			var rows []candidate
			err := page.Limit(pageSize).Select(requestexecution.FieldID, requestexecution.FieldModelID, requestexecution.FieldCreatedAt).Modify(func(q *sql.Selector) {
				c := q.C(requestexecution.FieldSelection)
				q.AppendSelectExprAs(sqljson.ValuePath(c, sqljson.Path("ws_endpoint"), sqljson.Unquote(true)), "endpoint").
					AppendSelectExprAs(sqljson.ValuePath(c, sqljson.Path("ws_identity"), sqljson.Unquote(true)), "identity").
					AppendSelectExprAs(sqljson.ValuePath(c, sqljson.Path("ws_evidence"), sqljson.Unquote(true)), "evidence")
			}).Scan(ctx, &rows)
			if err != nil {
				return struct{}{}, err
			}
			for _, row := range rows {
				var observed ChannelWebSocketEvidence
				if err := json.Unmarshal(row.Evidence, &observed); err != nil {
					return struct{}{}, err
				}
				if !validWebSocketRateLimit(observed, now) {
					continue
				}
				if evidence.CheckedAt == nil || observed.CheckedAt.After(*evidence.CheckedAt) ||
					observed.CheckedAt.Equal(*evidence.CheckedAt) && row.ID > selected.ID {
					selected, evidence = row, observed
				}
			}
			if len(rows) < pageSize {
				break
			}
			before = rows[len(rows)-1]
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if evidence.CheckedAt != nil {
		key := WebSocketScope{ChannelID: ch.ID, Profile: ch.wsProfile, Model: evidence.Model, EndpointRef: selected.Endpoint, CredentialRef: selected.Identity}
		sample := cache.entries[key]
		sample.observeMappedModel(selected.ModelID)
		sample.mergeRateLimit(evidence, selected.ID, time.Now())
		cache.put(key, sample)
	}
	// A live observation may have arrived while the database was being read.
	return cache.probeRateLimit(ch, model, time.Now()), nil
}
