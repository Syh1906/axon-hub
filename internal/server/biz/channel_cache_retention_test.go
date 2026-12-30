package biz

import (
	"context"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/budgetcharge"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/ent/usagearchive"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/budget"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/llm"
)

type retentionTestFixture struct {
	t      *testing.T
	db     *ent.Client
	sys    *SystemService
	svc    *ChannelCacheRetentionService
	setup  context.Context
	owner  *ent.User
	proj1  *ent.Project
	proj2  *ent.Project
	key1   *ent.APIKey
	key2   *ent.APIKey
	keyP2  *ent.APIKey
	now    time.Time
	seqNum int
}

func newRetentionTestFixture(t *testing.T) *retentionTestFixture {
	t.Helper()
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })

	setup := authz.WithTestBypass(ent.NewContext(context.Background(), db))
	cacheCfg := xcache.Config{Mode: xcache.ModeMemory}
	sys := NewSystemService(SystemServiceParams{CacheConfig: cacheCfg, Ent: db})
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	svc := NewChannelCacheRetentionService(db, sys, cacheCfg)
	svc.now = func() time.Time { return now }

	owner := db.User.Create().
		SetEmail("owner@example.com").
		SetPassword("hash").
		SetFirstName("Owner").
		SetLastName("User").
		SetIsOwner(true).
		SetStatus(user.StatusActivated).
		SaveX(setup)

	proj1 := db.Project.Create().SetName("Proj 1").SetStatus(project.StatusActive).SaveX(setup)
	proj2 := db.Project.Create().SetName("Proj 2").SetStatus(project.StatusActive).SaveX(setup)

	key1 := db.APIKey.Create().
		SetName("k1").SetKey("ah-k1").SetUserID(owner.ID).SetProjectID(proj1.ID).
		SetType(apikey.TypeUser).SetStatus(apikey.StatusEnabled).SaveX(setup)
	key2 := db.APIKey.Create().
		SetName("k2").SetKey("ah-k2").SetUserID(owner.ID).SetProjectID(proj1.ID).
		SetType(apikey.TypeUser).SetStatus(apikey.StatusEnabled).SaveX(setup)
	keyP2 := db.APIKey.Create().
		SetName("kp2").SetKey("ah-kp2").SetUserID(owner.ID).SetProjectID(proj2.ID).
		SetType(apikey.TypeUser).SetStatus(apikey.StatusEnabled).SaveX(setup)

	return &retentionTestFixture{
		t:     t,
		db:    db,
		sys:   sys,
		svc:   svc,
		setup: setup,
		owner: owner,
		proj1: proj1,
		proj2: proj2,
		key1:  key1,
		key2:  key2,
		keyP2: keyP2,
		now:   now,
	}
}

func (f *retentionTestFixture) newChannel(name string, chType channel.Type, status channel.Status, websiteURL, baseURL string, tags []string) *ent.Channel {
	return f.db.Channel.Create().
		SetName(name).
		SetType(chType).
		SetStatus(status).
		SetWebsiteURL(websiteURL).
		SetBaseURL(baseURL).
		SetTags(tags).
		SetCredentials(objects.ChannelCredentials{APIKey: "secret-api-key"}).
		SetSupportedModels([]string{"claude-sonnet-4", "gpt-5"}).
		SetDefaultTestModel("claude-sonnet-4").
		SaveX(f.setup)
}

type seedTurnSpec struct {
	projectID             int
	apiKeyID              int
	userID                *int
	source                request.Source
	sessionID             string
	routingThreadID       *int
	traceID               int
	channelID             int
	modelID               string
	reqStatus             request.Status
	execStatus            requestexecution.Status
	createdAt             time.Time
	latencyMs             *int64
	promptTokens          int64
	cachedTokens          int64
	cachedReported        *bool
	writeCachedTokens     int64
	selection             *objects.RequestExecutionSelection
	channelAPIKeyIndex    *int
	skipUsage             bool
	extraUsageSameChannel bool
}

func (f *retentionTestFixture) seedTurn(spec seedTurnSpec) (*ent.Request, *ent.RequestExecution, *ent.UsageLog) {
	if spec.projectID == 0 {
		spec.projectID = f.proj1.ID
	}
	if spec.source == "" {
		spec.source = request.SourceAPI
	}
	if spec.source == request.SourceAPI && spec.apiKeyID == 0 {
		spec.apiKeyID = f.key1.ID
	}
	if spec.reqStatus == "" {
		spec.reqStatus = request.StatusCompleted
	}
	if spec.execStatus == "" {
		spec.execStatus = requestexecution.StatusCompleted
	}
	if spec.modelID == "" {
		spec.modelID = "claude-sonnet-4"
	}

	reqBuilder := f.db.Request.Create().
		SetProjectID(spec.projectID).
		SetSource(spec.source).
		SetModelID(spec.modelID).
		SetStatus(spec.reqStatus).
		SetChannelID(spec.channelID).
		SetCreatedAt(spec.createdAt).
		SetUpdatedAt(spec.createdAt).
		SetRequestBody(objects.JSONRawMessage(`{}`))
	if spec.apiKeyID > 0 {
		reqBuilder.SetAPIKeyID(spec.apiKeyID)
	}
	if spec.userID != nil {
		reqBuilder.SetUserID(*spec.userID)
	}
	if spec.sessionID != "" {
		reqBuilder.SetClientSessionID(spec.sessionID)
	}
	if spec.routingThreadID != nil {
		reqBuilder.SetRoutingThreadID(*spec.routingThreadID)
	}
	if spec.traceID > 0 {
		reqBuilder.SetTraceID(spec.traceID)
	}
	if spec.latencyMs != nil {
		reqBuilder.SetMetricsLatencyMs(*spec.latencyMs)
	}
	req := reqBuilder.SaveX(f.setup)

	execBuilder := f.db.RequestExecution.Create().
		SetProjectID(spec.projectID).
		SetRequestID(req.ID).
		SetChannelID(spec.channelID).
		SetModelID(spec.modelID).
		SetStatus(spec.execStatus).
		SetCreatedAt(spec.createdAt).
		SetUpdatedAt(spec.createdAt).
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetBillingDispatched(true)
	if spec.latencyMs != nil {
		execBuilder.SetMetricsLatencyMs(*spec.latencyMs)
	}
	if spec.selection != nil {
		execBuilder.SetSelection(spec.selection)
	}
	if spec.channelAPIKeyIndex != nil {
		execBuilder.SetChannelAPIKeyIndex(*spec.channelAPIKeyIndex)
	}
	exec := execBuilder.SaveX(f.setup)

	req = f.db.Request.UpdateOneID(req.ID).SetResultExecutionID(exec.ID).SaveX(f.setup)

	if spec.skipUsage {
		return req, exec, nil
	}

	uBuilder := f.db.UsageLog.Create().
		SetProjectID(spec.projectID).
		SetRequestID(req.ID).
		SetChannelID(spec.channelID).
		SetModelID(spec.modelID).
		SetSource(usagelog.Source(spec.source)).
		SetPromptTokens(spec.promptTokens).
		SetPromptCachedTokens(spec.cachedTokens).
		SetPromptWriteCachedTokens(spec.writeCachedTokens).
		SetCompletionTokens(100).
		SetTotalTokens(spec.promptTokens + 100).
		SetCreatedAt(spec.createdAt).
		SetUpdatedAt(spec.createdAt)
	if spec.apiKeyID > 0 {
		uBuilder.SetAPIKeyID(spec.apiKeyID)
	}
	if !spec.extraUsageSameChannel {
		uBuilder.SetExecutionID(exec.ID)
	}
	if spec.cachedReported != nil {
		uBuilder.SetPromptCachedTokensReported(*spec.cachedReported)
	}
	u := uBuilder.SaveX(f.setup)

	if spec.extraUsageSameChannel {
		f.db.UsageLog.Create().
			SetProjectID(spec.projectID).
			SetRequestID(req.ID).
			SetChannelID(spec.channelID).
			SetModelID(spec.modelID).
			SetSource(usagelog.Source(spec.source)).
			SetPromptTokens(spec.promptTokens).
			SetPromptCachedTokens(spec.cachedTokens).
			SetCompletionTokens(50).
			SetTotalTokens(spec.promptTokens + 50).
			SetCreatedAt(spec.createdAt).
			SetUpdatedAt(spec.createdAt).
			SaveX(f.setup)
	}

	return req, exec, u
}

func (f *retentionTestFixture) serviceAccountCtx(projID int, keyScopes ...scopes.ScopeSlug) context.Context {
	f.seqNum++
	slugs := make([]string, len(keyScopes))
	for i, sc := range keyScopes {
		slugs[i] = string(sc)
	}
	sa := f.db.APIKey.Create().
		SetName(fmt.Sprintf("sa-%d", f.seqNum)).
		SetKey(fmt.Sprintf("ah-sa-%d", f.seqNum)).
		SetUserID(f.owner.ID).
		SetProjectID(projID).
		SetType(apikey.TypeServiceAccount).
		SetStatus(apikey.StatusEnabled).
		SetScopes(slugs).
		SaveX(f.setup)
	ctx := ent.NewContext(context.Background(), f.db)
	ctx = contexts.WithAPIKey(ctx, sa)
	ctx = contexts.WithProjectID(ctx, projID)
	ctx, err := authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeAPIKey, APIKeyID: &sa.ID})
	require.NoError(f.t, err)
	return ctx
}

func TestChannelCacheRetention_IdentityAndCacheReportEvidence(t *testing.T) {
	f := newRetentionTestFixture(t)
	ch := f.newChannel("Primary", channel.TypeAnthropic, channel.StatusEnabled, "https://Console.Example.COM:443/app?x=1#top", "https://secret-upstream.internal/v1", []string{"prod", "us"})

	winStart := f.now.Add(-6 * time.Hour)
	winEnd := f.now
	base := winStart.Add(10 * time.Minute)
	lat := int64(2000)

	// 1. Same key_ref + same channel_api_key_index -> valid hit + confirmed invalidation (explicit reported=true)
	f.seedTurn(seedTurnSpec{
		sessionID: "s-same", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A", UpstreamRef: "ep-1"}, channelAPIKeyIndex: lo.ToPtr(1),
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-same", channelID: ch.ID, createdAt: base.Add(602 * time.Second), latencyMs: &lat, // gap = 600s -> validHit
		promptTokens: 22000, cachedTokens: 18000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A", UpstreamRef: "ep-1"}, channelAPIKeyIndex: lo.ToPtr(1),
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-same", channelID: ch.ID, createdAt: base.Add(1504 * time.Second), latencyMs: &lat, // gap = 900s -> confirmed invalidation
		promptTokens: 24000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A", UpstreamRef: "ep-1"}, channelAPIKeyIndex: lo.ToPtr(1),
	})

	// 2. Reordered key_index (1 -> 2) with SAME key_ref + explicit reported=true -> STILL confirmed same identity -> invalidationSampleCount!
	f.seedTurn(seedTurnSpec{
		sessionID: "s-reordered", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-B"}, channelAPIKeyIndex: lo.ToPtr(1),
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-reordered", channelID: ch.ID, createdAt: base.Add(402 * time.Second), latencyMs: &lat, // gap = 400s
		promptTokens: 21000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-B"}, channelAPIKeyIndex: lo.ToPtr(2),
	})

	// 3. Switched credential (key-A -> key-C) even with SAME channel_api_key_index=1 -> excluded from ALL 5 buckets (both hit and miss!)
	f.seedTurn(seedTurnSpec{
		sessionID: "s-key-switch", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"}, channelAPIKeyIndex: lo.ToPtr(1),
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-key-switch", channelID: ch.ID, createdAt: base.Add(502 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 20000, cachedReported: lo.ToPtr(true), // hit on different key -> MUST be excluded!
		selection: &objects.RequestExecutionSelection{KeyRef: "key-C"}, channelAPIKeyIndex: lo.ToPtr(1),
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-key-switch", channelID: ch.ID, createdAt: base.Add(1004 * time.Second), latencyMs: &lat,
		promptTokens: 24000, cachedTokens: 0, cachedReported: lo.ToPtr(true), // miss on different key -> MUST be excluded!
		selection: &objects.RequestExecutionSelection{KeyRef: "key-D"}, channelAPIKeyIndex: lo.ToPtr(1),
	})

	// 4. Switched endpoint (ep-1 -> ep-2) with same key_ref -> excluded from ALL 5 buckets!
	f.seedTurn(seedTurnSpec{
		sessionID: "s-ep-switch", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A", UpstreamRef: "ep-1"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-ep-switch", channelID: ch.ID, createdAt: base.Add(702 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A", UpstreamRef: "ep-2"},
	})

	// 5. OAuth / legacy without key_ref -> hit counts as valid/active/partial, miss goes to unknownMissCount (NOT invalidationSampleCount)
	f.seedTurn(seedTurnSpec{
		sessionID: "s-oauth", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{}, // empty key_ref
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-oauth", channelID: ch.ID, createdAt: base.Add(102 * time.Second), latencyMs: &lat, // gap = 100s (< 300s) -> activeHitCount
		promptTokens: 21000, cachedTokens: 18000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-oauth", channelID: ch.ID, createdAt: base.Add(504 * time.Second), latencyMs: &lat, // gap = 400s, 20% hit -> partialHitCount
		promptTokens: 22000, cachedTokens: 4400, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-oauth", channelID: ch.ID, createdAt: base.Add(1006 * time.Second), latencyMs: &lat, // miss with no key_ref -> unknownMissCount
		promptTokens: 23000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{},
	})

	// 6. Same key_ref, but cache details NOT reported (reported=false and historical nil with 0 write) -> unknownMissCount!
	f.seedTurn(seedTurnSpec{
		sessionID: "s-unreported", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-unreported", channelID: ch.ID, createdAt: base.Add(402 * time.Second), latencyMs: &lat,
		promptTokens: 21000, cachedTokens: 0, cachedReported: lo.ToPtr(false),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "s-unreported", channelID: ch.ID, createdAt: base.Add(804 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 0, cachedReported: nil, writeCachedTokens: 0,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"},
	})

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)
	res, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
	})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)

	item := res.Items[0]
	require.Equal(t, "console.example.com", lo.FromPtr(item.WebsiteHost))
	require.Equal(t, 1, item.ValidSampleCount)
	require.Equal(t, 1, item.ActiveHitCount)
	require.Equal(t, 1, item.PartialHitCount)
	require.Equal(t, 2, item.InvalidationSampleCount) // s-same + s-reordered
	require.Equal(t, 3, item.UnknownMissCount)        // s-oauth + s-unreported(false) + s-unreported(nil)
	require.InDelta(t, 600.0, *item.AvgHitGapSeconds, 0.01)
	require.InDelta(t, 600.0, *item.P90HitGapSeconds, 0.01)
	require.InDelta(t, 600.0, *item.MaxHitGapSeconds, 0.01)
	require.False(t, item.SampleSufficient)
	require.Nil(t, item.EstimatedTtlSeconds)
}

func TestChannelCacheRetention_SessionSequenceOrderingAndAttribution(t *testing.T) {
	f := newRetentionTestFixture(t)
	chA := f.newChannel("ChA", channel.TypeAnthropic, channel.StatusEnabled, "https://site-a.example.com/v1", "https://internal-a.local", []string{"alpha"})
	chB := f.newChannel("ChB", channel.TypeAnthropic, channel.StatusEnabled, "https://site-b.example.com", "https://internal-b.local", []string{"beta"})

	winStart := f.now.Add(-4 * time.Hour)
	winEnd := f.now
	base := winStart.Add(30 * time.Minute)
	lat := int64(1000)

	// 1. A -> B -> A: filtering by ChA or websiteHost=site-a.example.com must NOT skip B to pair A->A!
	f.seedTurn(seedTurnSpec{
		sessionID: "aba", channelID: chA.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "aba", channelID: chB.ID, createdAt: base.Add(300 * time.Second), latencyMs: &lat,
		promptTokens: 21000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "kB"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "aba", channelID: chA.ID, createdAt: base.Add(1000 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 18000, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})

	// 2. Same client_session_id across DIFFERENT api_key_id in same project must NOT cross-wire!
	f.seedTurn(seedTurnSpec{
		sessionID: "shared-name", apiKeyID: f.key1.ID, channelID: chA.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "shared-name", apiKeyID: f.key2.ID, channelID: chA.ID, createdAt: base.Add(601 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 18000, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})

	// 3. Requests without session/trace ID count in full aggregation but NOT in continuation pairing.
	f.seedTurn(seedTurnSpec{
		sessionID: "", channelID: chA.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "", channelID: chA.ID, createdAt: base.Add(601 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 18000, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})

	// 4. Downstream canceled request whose upstream execution completed MUST remain in sequence
	// and act as the refresh predecessor for the next turn (gap = 400s, not 1000s!).
	f.seedTurn(seedTurnSpec{
		sessionID: "cancel-refresh", channelID: chA.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "cancel-refresh", channelID: chA.ID, createdAt: base.Add(601 * time.Second), latencyMs: &lat,
		reqStatus: request.StatusCanceled, execStatus: requestexecution.StatusCompleted,
		promptTokens: 21000, cachedTokens: 18000, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "cancel-refresh", channelID: chA.ID, createdAt: base.Add(1002 * time.Second), latencyMs: &lat, // gap from canceled-turn = 400s
		promptTokens: 22000, cachedTokens: 20000, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})

	// 5. Ambiguous multi-usage row without execution_id on same (req, ch, model) must NOT enter continuation samples.
	f.seedTurn(seedTurnSpec{
		sessionID: "multi-usage", channelID: chA.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "multi-usage", channelID: chA.ID, createdAt: base.Add(501 * time.Second), latencyMs: &lat,
		promptTokens: 21000, cachedTokens: 19000, selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
		extraUsageSameChannel: true,
	})

	// 6. Failed retry on ChB + final adopted execution on ChA: ChB's usage must stay on ChB, not misattributed to ChA!
	retryReq := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetSource(request.SourceAPI).
		SetModelID("claude-sonnet-4").SetStatus(request.StatusCompleted).SetChannelID(chA.ID).
		SetCreatedAt(base).SetUpdatedAt(base).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(f.setup)
	failedExec := f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(retryReq.ID).SetChannelID(chB.ID).
		SetModelID("claude-sonnet-4").SetStatus(requestexecution.StatusFailed).
		SetCreatedAt(base).SetUpdatedAt(base).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(f.setup)
	okExec := f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(retryReq.ID).SetChannelID(chA.ID).
		SetModelID("claude-sonnet-4").SetStatus(requestexecution.StatusCompleted).
		SetCreatedAt(base).SetUpdatedAt(base).SetRequestBody(objects.JSONRawMessage(`{}`)).SaveX(f.setup)
	f.db.Request.UpdateOneID(retryReq.ID).SetResultExecutionID(okExec.ID).ExecX(f.setup)
	f.db.UsageLog.Create().
		SetProjectID(f.proj1.ID).SetRequestID(retryReq.ID).SetExecutionID(failedExec.ID).
		SetChannelID(chB.ID).SetModelID("claude-sonnet-4").SetSource(usagelog.SourceAPI).
		SetPromptTokens(5000).SetPromptCachedTokens(4000).SetCompletionTokens(0).SetTotalTokens(5000).
		SetCreatedAt(base).SetUpdatedAt(base).SaveX(f.setup)
	f.db.UsageLog.Create().
		SetProjectID(f.proj1.ID).SetRequestID(retryReq.ID).SetExecutionID(okExec.ID).
		SetChannelID(chA.ID).SetModelID("claude-sonnet-4").SetSource(usagelog.SourceAPI).
		SetPromptTokens(6000).SetPromptCachedTokens(0).SetCompletionTokens(100).SetTotalTokens(6100).
		SetCreatedAt(base).SetUpdatedAt(base).SaveX(f.setup)

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)

	// Filter by websiteHosts=["site-a.example.com"]
	res, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime:    &winStart,
		EndTime:      &winEnd,
		WebsiteHosts: []string{"SITE-A.EXAMPLE.COM"},
	})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)

	itemA := res.Items[0]
	require.Equal(t, chA.ID, itemA.ChannelID.ID)
	// Only cancel-refresh produced valid hits: (turn1->canceled-turn2: 600s) and (canceled-turn2->turn3: 400s).
	require.Equal(t, 2, itemA.ValidSampleCount)
	require.InDelta(t, 600.0, *itemA.MaxHitGapSeconds, 0.01)
	require.InDelta(t, 500.0, *itemA.AvgHitGapSeconds, 0.01)

	// Check ChB directly: it kept the 5000/4000 failed-retry usage + 21000/0 ABA usage.
	resB, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime:  &winStart,
		EndTime:    &winEnd,
		ChannelIDs: []objects.GUID{{ID: chB.ID, Type: ent.TypeChannel}},
	})
	require.NoError(t, err)
	require.Len(t, resB.Items, 1)
	require.Equal(t, int64(26000), resB.Items[0].TotalInputTokens)
	require.Equal(t, int64(4000), resB.Items[0].TotalCachedTokens)
	require.InDelta(t, 4000.0/26000.0, *resB.Items[0].AvgCacheHitRate, 1e-6)
}

func TestChannelCacheRetention_CrossWindowLongLatencyPredecessorAndRawCoverage(t *testing.T) {
	f := newRetentionTestFixture(t)
	ch := f.newChannel("LongRun", channel.TypeAnthropic, channel.StatusEnabled, "https://long.example.com", "https://internal.local", nil)

	winStart := f.now.Add(-24 * time.Hour)
	winEnd := f.now

	// Predecessor STARTED 30s BEFORE (winStart - maxGapSeconds), but took 60s to complete,
	// so it COMPLETED 30s AFTER (winStart - maxGapSeconds)!
	maxGap := time.Duration(defaultCacheRetentionMaxGapSec) * time.Second
	prevStart := winStart.Add(-maxGap).Add(-30 * time.Second)
	prevLatency := int64(60_000) // completes at winStart - maxGap + 30s
	currStart := winStart.Add(10 * time.Second)
	// Real idle gap = (winStart + 10s) - (winStart - maxGap + 30s) = maxGap - 20s <= maxGap!
	currLatency := int64(1000)

	f.seedTurn(seedTurnSpec{
		sessionID: "cross-win", channelID: ch.ID, createdAt: prevStart, latencyMs: &prevLatency,
		promptTokens: 15000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "cross-win", channelID: ch.ID, createdAt: currStart, latencyMs: &currLatency,
		promptTokens: 16000, cachedTokens: 14000, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
	})

	// Also verify thread_id & standalone trace_id partitioning across window boundary.
	th := f.db.Thread.Create().SetProjectID(f.proj1.ID).SetThreadID("th-ext-1").SaveX(f.setup)
	tr1 := f.db.Trace.Create().SetProjectID(f.proj1.ID).SetTraceID("tr-1").SetThreadID(th.ID).SaveX(f.setup)
	tr2 := f.db.Trace.Create().SetProjectID(f.proj1.ID).SetTraceID("tr-2").SetThreadID(th.ID).SaveX(f.setup)
	f.seedTurn(seedTurnSpec{
		traceID: tr1.ID, channelID: ch.ID, createdAt: winStart.Add(-500 * time.Second), latencyMs: &currLatency,
		promptTokens: 15000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
	})
	f.seedTurn(seedTurnSpec{
		traceID: tr2.ID, channelID: ch.ID, createdAt: winStart.Add(101 * time.Second), latencyMs: &currLatency, // gap = 600s
		promptTokens: 16000, cachedTokens: 15000, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
	})

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)
	res, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
	})
	require.NoError(t, err)
	require.False(t, res.PartialRawCoverage)
	require.NotNil(t, res.RawDataAvailableFrom)
	require.Len(t, res.Items, 1)
	require.Equal(t, 2, res.Items[0].ValidSampleCount)
	require.InDelta(t, float64(defaultCacheRetentionMaxGapSec-20), *res.Items[0].MaxHitGapSeconds, 0.5)

	// Now insert an archived row inside [winStart, winEnd) to simulate partial raw cleanup.
	archivedAt := winStart.Add(2 * time.Hour)
	f.db.UsageArchive.Create().
		SetKind(usagearchive.KindRequest).
		SetSourceID(99999).
		SetRequestID(99999).
		SetProjectID(f.proj1.ID).
		SetModelID("claude-sonnet-4").
		SetOccurredAt(archivedAt).
		SaveX(f.setup)

	// Shift window slightly to bypass cache
	winEnd2 := winEnd.Add(-1 * time.Second)
	res2, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd2,
	})
	require.NoError(t, err)
	require.True(t, res2.PartialRawCoverage)
	require.NotNil(t, res2.RawDataAvailableFrom)
	require.True(t, res2.RawDataAvailableFrom.Equal(archivedAt))
}

func TestChannelCacheRetention_SampleThresholdAndTTLClamping(t *testing.T) {
	f := newRetentionTestFixture(t)
	ch19 := f.newChannel("Ch19", channel.TypeAnthropic, channel.StatusEnabled, "https://ch19.example.com", "https://int19", nil)
	ch20 := f.newChannel("Ch20", channel.TypeAnthropic, channel.StatusEnabled, "https://ch20.example.com", "https://int20", nil)
	chInv := f.newChannel("ChInv", channel.TypeAnthropic, channel.StatusEnabled, "https://chinv.example.com", "https://intinv", nil)

	winStart := f.now.Add(-20 * 24 * time.Hour)
	winEnd := f.now
	lat := int64(1000)

	seedValidChain := func(chID int, prefix string, validCount int, gapSec int) {
		cur := winStart.Add(time.Hour)
		f.seedTurn(seedTurnSpec{
			sessionID: prefix, channelID: chID, createdAt: cur, latencyMs: &lat,
			promptTokens: 12000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
		})
		for i := range validCount {
			cur = cur.Add(time.Duration(gapSec)*time.Second + time.Second)
			f.seedTurn(seedTurnSpec{
				sessionID: prefix, channelID: chID, createdAt: cur, latencyMs: &lat,
				promptTokens: int64(12000 + (i+1)*100), cachedTokens: int64(10000 + (i+1)*100),
				selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
			})
		}
	}

	// 19 valid samples -> sampleSufficient=false, estimatedTtlSeconds=nil
	seedValidChain(ch19.ID, "s19", 19, 1000)
	// 20 valid samples with gap=600000s -> 600000*1.2=720000 clamped to maxGapSeconds=604800
	for i := range 20 {
		t0 := winStart.Add(time.Duration(i+1) * time.Hour)
		sid := fmt.Sprintf("s20-%d", i)
		f.seedTurn(seedTurnSpec{
			sessionID: sid, channelID: ch20.ID, createdAt: t0, latencyMs: &lat,
			promptTokens: 15000, cachedTokens: 0, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
		})
		f.seedTurn(seedTurnSpec{
			sessionID: sid, channelID: ch20.ID, createdAt: t0.Add(600001 * time.Second), latencyMs: &lat, // gap = 600000s
			promptTokens: 16000, cachedTokens: 14000, selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
		})
	}

	// 20 valid samples at 3600s + 5 confirmed same-identity invalidations at [4000, 4100, 4200, 4300, 4400]
	// P25 = 4100, floor(4100*0.9) = 3690; raw cand = round(3600*1.2/300)*300 = 4200 -> clamped to 3690 (>= 3600).
	seedValidChain(chInv.ID, "sinv-hit", 20, 3600)
	for i, invGap := range []int{4000, 4100, 4200, 4300, 4400} {
		t0 := winStart.Add(time.Duration(i+1) * 10 * time.Hour)
		sid := fmt.Sprintf("sinv-miss-%d", i)
		f.seedTurn(seedTurnSpec{
			sessionID: sid, channelID: chInv.ID, createdAt: t0, latencyMs: &lat,
			promptTokens: 15000, cachedTokens: 12000, cachedReported: lo.ToPtr(true),
			selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
		})
		f.seedTurn(seedTurnSpec{
			sessionID: sid, channelID: chInv.ID, createdAt: t0.Add(time.Duration(invGap+1) * time.Second), latencyMs: &lat,
			promptTokens: 16000, cachedTokens: 0, cachedReported: lo.ToPtr(true),
			selection: &objects.RequestExecutionSelection{KeyRef: "k1"},
		})
	}

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)
	res, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
	})
	require.NoError(t, err)
	require.Len(t, res.Items, 3)

	byCh := make(map[int]*ChannelModelCacheRetentionStat)
	for _, it := range res.Items {
		byCh[it.ChannelID.ID] = it
	}

	require.Equal(t, 19, byCh[ch19.ID].ValidSampleCount)
	require.False(t, byCh[ch19.ID].SampleSufficient)
	require.Nil(t, byCh[ch19.ID].EstimatedTtlSeconds)

	require.Equal(t, 20, byCh[ch20.ID].ValidSampleCount)
	require.True(t, byCh[ch20.ID].SampleSufficient)
	require.NotNil(t, byCh[ch20.ID].EstimatedTtlSeconds)
	require.Equal(t, defaultCacheRetentionMaxGapSec, *byCh[ch20.ID].EstimatedTtlSeconds)

	require.Equal(t, 20, byCh[chInv.ID].ValidSampleCount)
	require.Equal(t, 5, byCh[chInv.ID].InvalidationSampleCount)
	require.True(t, byCh[chInv.ID].SampleSufficient)
	require.NotNil(t, byCh[chInv.ID].EstimatedTtlSeconds)
	require.Equal(t, 3690, *byCh[chInv.ID].EstimatedTtlSeconds)
}

func TestChannelCacheRetention_DeletedChannelsZeroTokensPaginationAndCacheIsolation(t *testing.T) {
	f := newRetentionTestFixture(t)
	chSoft := f.newChannel("SoftDeleted", channel.TypeOpenai, channel.StatusArchived, "", "https://secret-base.example.com/v1", []string{"legacy"})
	f.db.Channel.DeleteOneID(chSoft.ID).ExecX(f.setup) // soft delete

	winStart := f.now.Add(-2 * time.Hour)
	winEnd := f.now
	at := winStart.Add(30 * time.Minute)

	// Soft-deleted channel with 0 prompt tokens -> avgCacheHitRate must be nil, websiteHost must be nil (NOT base_url!)
	f.seedTurn(seedTurnSpec{
		sessionID: "soft", channelID: chSoft.ID, modelID: "gpt-5", createdAt: at,
		promptTokens: 0, cachedTokens: 0,
	})

	// Hard-deleted channel (ID 9999 does not exist in channels table) with snapshot name on execution.
	f.seedTurn(seedTurnSpec{
		sessionID: "hard", channelID: 9999, modelID: "gpt-5", createdAt: at,
		promptTokens: 1000, cachedTokens: 500,
		selection: &objects.RequestExecutionSelection{ChannelName: "Ghost Channel"},
	})

	// Project 2 data on same channel ID -> MUST NEVER appear in Project 1 query or cache!
	f.seedTurn(seedTurnSpec{
		projectID: f.proj2.ID, apiKeyID: f.keyP2.ID, sessionID: "p2", channelID: chSoft.ID, modelID: "gpt-5", createdAt: at,
		promptTokens: 50000, cachedTokens: 45000,
	})

	saP1 := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)
	saP2 := f.serviceAccountCtx(f.proj2.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)

	// Query Project 1 (populates cache for proj1), paginated limit=1 offset=0 then offset=1
	page1, err := f.svc.QueryStats(saP1, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
		Limit:     lo.ToPtr(1),
		Offset:    lo.ToPtr(0),
	})
	require.NoError(t, err)
	require.Equal(t, 2, page1.TotalCount)
	require.True(t, page1.HasMore)
	require.Len(t, page1.Items, 1)

	page2, err := f.svc.QueryStats(saP1, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
		Limit:     lo.ToPtr(1),
		Offset:    lo.ToPtr(1),
	})
	require.NoError(t, err)
	require.Equal(t, 2, page2.TotalCount)
	require.False(t, page2.HasMore)
	require.Len(t, page2.Items, 1)

	// Combine both pages and verify soft-deleted vs hard-deleted metadata
	all := append(page1.Items, page2.Items...)
	byID := map[int]*ChannelModelCacheRetentionStat{
		all[0].ChannelID.ID: all[0],
		all[1].ChannelID.ID: all[1],
	}

	softStat := byID[chSoft.ID]
	require.True(t, softStat.ChannelDeleted)
	require.Equal(t, "SoftDeleted", lo.FromPtr(softStat.ChannelName))
	require.Equal(t, "archived", lo.FromPtr(softStat.ChannelStatus))
	require.Nil(t, softStat.WebsiteHost) // MUST NOT fall back to base_url
	require.Nil(t, softStat.AvgCacheHitRate)
	require.Equal(t, int64(0), softStat.TotalInputTokens)

	hardStat := byID[9999]
	require.True(t, hardStat.ChannelDeleted)
	require.Equal(t, "Ghost Channel", lo.FromPtr(hardStat.ChannelName))
	require.Nil(t, hardStat.ChannelType)
	require.Nil(t, hardStat.ChannelStatus)
	require.Empty(t, hardStat.ChannelTags)
	require.Nil(t, hardStat.WebsiteHost)
	require.InDelta(t, 0.5, *hardStat.AvgCacheHitRate, 1e-6)

	// Query Project 2 with the exact same window -> MUST NOT hit Project 1's cache!
	resP2, err := f.svc.QueryStats(saP2, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
	})
	require.NoError(t, err)
	require.Equal(t, 1, resP2.TotalCount)
	require.Equal(t, int64(50000), resP2.Items[0].TotalInputTokens)
	require.Equal(t, int64(45000), resP2.Items[0].TotalCachedTokens)

	// Non-existent channelID returns empty list without error.
	resEmpty, err := f.svc.QueryStats(saP1, &ChannelModelCacheRetentionFilter{
		StartTime:  &winStart,
		EndTime:    &winEnd,
		ChannelIDs: []objects.GUID{{ID: 888888, Type: ent.TypeChannel}},
	})
	require.NoError(t, err)
	require.Equal(t, 0, resEmpty.TotalCount)
	require.False(t, resEmpty.HasMore)
	require.Empty(t, resEmpty.Items)
}

func TestChannelCacheRetention_ValidationAndAuthzErrors(t *testing.T) {
	f := newRetentionTestFixture(t)
	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)

	// Single startTime without endTime -> error
	_, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: lo.ToPtr(f.now.Add(-time.Hour)),
	})
	require.Error(t, err)
	coded, ok := xerrors.IsCodedError(err)
	require.True(t, ok)
	require.Equal(t, xerrors.ErrCodeInvalidInput, coded.Code)

	// startTime >= endTime -> error
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: lo.ToPtr(f.now),
		EndTime:   lo.ToPtr(f.now),
	})
	require.Error(t, err)

	// Span > 30 days -> error (not silently truncated)
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: lo.ToPtr(f.now.Add(-31 * 24 * time.Hour)),
		EndTime:   lo.ToPtr(f.now),
	})
	require.Error(t, err)

	// Invalid limit / offset -> error
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{Limit: lo.ToPtr(0)})
	require.Error(t, err)
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{Limit: lo.ToPtr(1001)})
	require.Error(t, err)
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{Offset: lo.ToPtr(-1)})
	require.Error(t, err)

	// Service account passing mismatched projectID -> FORBIDDEN
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		ProjectID: &objects.GUID{ID: f.proj2.ID, Type: ent.TypeProject},
	})
	require.Error(t, err)
	coded, ok = xerrors.IsCodedError(err)
	require.True(t, ok)
	require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)

	// Service account missing read_channels -> FORBIDDEN
	saNoCh := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests)
	_, err = f.svc.QueryStats(saNoCh, nil)
	require.Error(t, err)
	coded, ok = xerrors.IsCodedError(err)
	require.True(t, ok)
	require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)

	// Service account missing read_requests -> FORBIDDEN
	saNoReq := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadChannels)
	_, err = f.svc.QueryStats(saNoReq, nil)
	require.Error(t, err)
	coded, ok = xerrors.IsCodedError(err)
	require.True(t, ok)
	require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)

	// Personal API key -> FORBIDDEN
	personalKey := f.db.APIKey.Create().
		SetName("personal").SetKey("ah-personal").SetUserID(f.owner.ID).SetProjectID(f.proj1.ID).
		SetType(apikey.TypePersonal).SetStatus(apikey.StatusEnabled).
		SetScopes([]string{string(scopes.ScopeReadRequests), string(scopes.ScopeReadChannels)}).
		SaveX(f.setup)
	personalCtx := contexts.WithAPIKey(ent.NewContext(context.Background(), f.db), personalKey)
	personalCtx = contexts.WithProjectID(personalCtx, f.proj1.ID)
	personalCtx, err = authz.WithPrincipal(personalCtx, authz.Principal{Type: authz.PrincipalTypeAPIKey, APIKeyID: &personalKey.ID})
	require.NoError(t, err)
	_, err = f.svc.QueryStats(personalCtx, nil)
	require.Error(t, err)
	coded, ok = xerrors.IsCodedError(err)
	require.True(t, ok)
	require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)
}

func TestChannelCacheRetention_StoragePolicyCoverageAndTagModelORFilters(t *testing.T) {
	f := newRetentionTestFixture(t)
	ch1 := f.newChannel("Ch1", channel.TypeAnthropic, channel.StatusEnabled, "https://one.example.com", "https://int1", []string{"us", "tier1"})
	ch2 := f.newChannel("Ch2", channel.TypeOpenai, channel.StatusEnabled, "https://two.example.com", "https://int2", []string{"eu"})

	// Enable 7-day retention policy for requests.
	require.NoError(t, f.sys.SetStoragePolicy(f.setup, &StoragePolicy{
		CleanupOptions: []CleanupOption{
			{ResourceType: CleanupResourceRequests, Enabled: true, CleanupDays: 7},
			{ResourceType: CleanupResourceUsageLogs, Enabled: false, CleanupDays: 60},
		},
	}))

	at := f.now.Add(-2 * time.Hour)
	f.seedTurn(seedTurnSpec{sessionID: "s1", channelID: ch1.ID, modelID: "claude-sonnet-4", createdAt: at, promptTokens: 20000, cachedTokens: 10000})
	f.seedTurn(seedTurnSpec{sessionID: "s2", channelID: ch2.ID, modelID: "gpt-5", createdAt: at, promptTokens: 30000, cachedTokens: 15000})

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)

	// 10-day window starts before 7-day policy cutoff -> partialRawCoverage=true.
	start10d := f.now.AddDate(0, 0, -10)
	endNow := f.now
	res10d, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime:   &start10d,
		EndTime:     &endNow,
		ChannelTags: []string{"tier1", "eu"}, // OR match -> returns both
	})
	require.NoError(t, err)
	require.True(t, res10d.PartialRawCoverage)
	require.NotNil(t, res10d.RawDataAvailableFrom)
	require.True(t, res10d.RawDataAvailableFrom.Equal(f.now.AddDate(0, 0, -7)))
	require.Equal(t, 2, res10d.TotalCount)

	// 3-day window is within 7-day policy cutoff -> partialRawCoverage=false.
	start3d := f.now.AddDate(0, 0, -3)
	res3d, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: &start3d,
		EndTime:   &endNow,
		ModelIDs:  []string{"gpt-5"},
	})
	require.NoError(t, err)
	require.False(t, res3d.PartialRawCoverage)
	require.Equal(t, 1, res3d.TotalCount)
	require.Equal(t, ch2.ID, res3d.Items[0].ChannelID.ID)
	require.Equal(t, "gpt-5", res3d.Items[0].ModelID)
}

type retentionEmptyRows struct{ sql.ColumnScanner }

func (retentionEmptyRows) Columns() ([]string, error) { return []string{}, nil }
func (retentionEmptyRows) Next() bool                 { return false }
func (retentionEmptyRows) Err() error                 { return nil }
func (retentionEmptyRows) Close() error               { return nil }

type retentionPostgresCaptureDriver struct {
	queries []string
}

func (d *retentionPostgresCaptureDriver) Query(_ context.Context, query string, _ any, rows any) error {
	d.queries = append(d.queries, query)
	rows.(*sql.Rows).ColumnScanner = retentionEmptyRows{}
	return nil
}

func (*retentionPostgresCaptureDriver) Exec(context.Context, string, any, any) error { return nil }
func (d *retentionPostgresCaptureDriver) Tx(context.Context) (dialect.Tx, error)     { return d, nil }
func (*retentionPostgresCaptureDriver) Commit() error                                { return nil }
func (*retentionPostgresCaptureDriver) Rollback() error                              { return nil }
func (*retentionPostgresCaptureDriver) Close() error                                 { return nil }
func (*retentionPostgresCaptureDriver) Dialect() string                              { return dialect.Postgres }

// Exercise the production SQL builders against a PostgreSQL capture driver.
// SQLite tolerates MySQL backticks and cannot catch missing SetDialect calls.
func TestChannelCacheRetention_PostgresSQLDialectCompatibility(t *testing.T) {
	driver := &retentionPostgresCaptureDriver{}
	client := ent.NewClient(ent.Driver(driver))
	svc := NewChannelCacheRetentionService(client, nil, xcache.Config{Mode: xcache.ModeMemory})

	ctx := authz.WithTestBypass(t.Context())
	winStart := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	winEnd := winStart.Add(24 * time.Hour)
	q := parsedCacheRetentionQuery{
		projectID:   7,
		windowStart: winStart,
		windowEnd:   winEnd,
		channelIDs:  []int{1, 2},
		modelIDs:    []string{"claude-sonnet-4"},
	}

	_, err := svc.queryFullUsageAgg(ctx, q)
	require.NoError(t, err)
	_, err = svc.queryInWindowSessionRequests(ctx, q.projectID, winStart, winEnd, q.modelIDs)
	require.NoError(t, err)
	_, err = svc.querySessionWindowRangeBatch(ctx, q.projectID, winStart.Add(-10*time.Minute), winStart, q.modelIDs, sessionKindClient, []string{"sess-a"}, nil, nil, nil)
	require.NoError(t, err)
	_, err = svc.querySessionWindowRangeBatch(ctx, q.projectID, winStart.Add(-10*time.Minute), winStart, q.modelIDs, sessionKindThread, nil, []int{11}, []int{22}, nil)
	require.NoError(t, err)
	_, err = svc.querySessionWindowRangeBatch(ctx, q.projectID, winStart.Add(-10*time.Minute), winStart, q.modelIDs, sessionKindTrace, nil, nil, nil, []int{33})
	require.NoError(t, err)
	_, err = svc.queryPriorIDsByClientSession(ctx, q.projectID, winStart, q.modelIDs, []string{"sess-a"})
	require.NoError(t, err)
	_, err = svc.queryPriorIDsByRoutingThread(ctx, q.projectID, winStart, q.modelIDs, []int{11})
	require.NoError(t, err)
	_, err = svc.queryPriorIDsByTraceThread(ctx, q.projectID, winStart, q.modelIDs, []int{22})
	require.NoError(t, err)
	_, err = svc.queryPriorIDsByTrace(ctx, q.projectID, winStart, q.modelIDs, []int{33})
	require.NoError(t, err)
	_, err = svc.loadChannelMetadata(ctx, q.projectID, []int{1, 2}, nil)
	require.NoError(t, err)

	require.GreaterOrEqual(t, len(driver.queries), 8)
	for i, captured := range driver.queries {
		require.NotContains(t, captured, "`", "Postgres query #%d emitted MySQL backtick: %s", i, captured)
		require.NotContains(t, captured, `"TRIM(`, "Postgres query #%d quoted TRIM expression: %s", i, captured)
	}
}

func TestChannelCacheRetention_WriteCacheAndSingleModalityGoToUnknownMiss(t *testing.T) {
	f := newRetentionTestFixture(t)
	ch := f.newChannel("AnthropicProxy", channel.TypeAnthropic, channel.StatusEnabled, "https://proxy.example.com", "https://internal.proxy", nil)
	chSvc := NewChannelServiceForTest(f.db)
	t.Cleanup(chSvc.Stop)
	usageSvc := NewUsageLogService(f.db, f.sys, chSvc)

	nowUTC := time.Now().UTC().Truncate(time.Second)
	f.svc.now = func() time.Time { return nowUTC }
	winStart := nowUTC.Add(-4 * time.Hour)
	winEnd := nowUTC.Add(5 * time.Minute)
	base := nowUTC.Add(-30 * time.Minute)
	lat := int64(1000)

	// Case A: Newly written rows via UsageLogService.CreateUsageLog where upstream omitted cache_read_input_tokens
	// (CachedTokensReported=false), even though cache_creation_input_tokens > 0 or a single modality cached detail is set.
	f.seedTurn(seedTurnSpec{
		sessionID: "new-write-only", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"},
	})
	reqWriteOnly, execWriteOnly, _ := f.seedTurn(seedTurnSpec{
		sessionID: "new-write-only", channelID: ch.ID, createdAt: base.Add(401 * time.Second), latencyMs: &lat,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"},
		skipUsage: true,
	})
	ulWriteOnly, err := usageSvc.CreateUsageLog(f.setup, CreateUsageLogParams{
		RequestID:     reqWriteOnly.ID,
		ExecutionID:   execWriteOnly.ID,
		ProjectID:     f.proj1.ID,
		ChannelID:     ch.ID,
		ActualModelID: "claude-sonnet-4",
		Source:        usagelog.SourceAPI,
		Format:        "anthropic/messages",
		APIKeyID:      &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens:         21000,
			CompletionTokens:     100,
			TotalTokens:          21100,
			CachedTokensReported: false, // upstream omitted cache_read_input_tokens
			PromptTokensDetails: &llm.PromptTokensDetails{
				CachedTokens:      0,
				WriteCachedTokens: 15000,
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, ulWriteOnly.PromptCachedTokensReported)
	require.False(t, *ulWriteOnly.PromptCachedTokensReported)

	reqModality, execModality, _ := f.seedTurn(seedTurnSpec{
		sessionID: "new-write-only", channelID: ch.ID, createdAt: base.Add(802 * time.Second), latencyMs: &lat,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-A"},
		skipUsage: true,
	})
	ulModality, err := usageSvc.CreateUsageLog(f.setup, CreateUsageLogParams{
		RequestID:     reqModality.ID,
		ExecutionID:   execModality.ID,
		ProjectID:     f.proj1.ID,
		ChannelID:     ch.ID,
		ActualModelID: "claude-sonnet-4",
		Source:        usagelog.SourceAPI,
		Format:        "openai/chat_completions",
		APIKeyID:      &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens:         22000,
			CompletionTokens:     100,
			TotalTokens:          22100,
			CachedTokensReported: false, // single modality cached detail without explicit total cache read
			PromptTokensDetails: &llm.PromptTokensDetails{
				CachedTokens: 0,
				CachedTokensDetails: &llm.CachedTokensDetails{
					TextTokens: lo.ToPtr(int64(0)),
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, ulModality.PromptCachedTokensReported)
	require.False(t, *ulModality.PromptCachedTokensReported)

	// Case B: Historical rows (prompt_cached_tokens_reported IS NULL) with write-cache tokens or a single modality cached detail.
	f.seedTurn(seedTurnSpec{
		sessionID: "legacy-write-only", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "key-B"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "legacy-write-only", channelID: ch.ID, createdAt: base.Add(401 * time.Second), latencyMs: &lat,
		promptTokens: 21000, cachedTokens: 0, cachedReported: nil, writeCachedTokens: 21000,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-B"},
	})
	_, _, legacyModUsage := f.seedTurn(seedTurnSpec{
		sessionID: "legacy-write-only", channelID: ch.ID, createdAt: base.Add(802 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 0, cachedReported: nil,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-B"},
	})
	f.db.UsageLog.UpdateOneID(legacyModUsage.ID).SetPromptTextCachedTokens(0).ExecX(f.setup)

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)
	res, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime: &winStart,
		EndTime:   &winEnd,
	})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)

	item := res.Items[0]
	require.Equal(t, 0, item.InvalidationSampleCount)
	require.Equal(t, 4, item.UnknownMissCount)

	// Late refresh via saveUsageLog must NOT downgrade an existing true PromptCachedTokensReported back to false.
	reqRefresh, execRefresh, _ := f.seedTurn(seedTurnSpec{
		sessionID: "refresh-keep-true", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-R"},
		skipUsage: true,
	})
	firstLog, err := usageSvc.CreateUsageLog(f.setup, CreateUsageLogParams{
		RequestID: reqRefresh.ID, ExecutionID: execRefresh.ID, ProjectID: f.proj1.ID,
		ChannelID: ch.ID, ActualModelID: "claude-sonnet-4", Source: usagelog.SourceAPI, Format: "anthropic/messages",
		APIKeyID: &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens: 20000, CompletionTokens: 100, TotalTokens: 20100,
			CachedTokensReported: true,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, firstLog.PromptCachedTokensReported)
	require.True(t, *firstLog.PromptCachedTokensReported)

	// Simulate delayed recovery payload where json:"-" stripped CachedTokensReported.
	refreshed, err := usageSvc.saveUsageLog(f.setup, CreateUsageLogParams{
		RequestID: reqRefresh.ID, ExecutionID: execRefresh.ID, ProjectID: f.proj1.ID,
		ChannelID: ch.ID, ActualModelID: "claude-sonnet-4", Source: usagelog.SourceAPI, Format: "anthropic/messages",
		APIKeyID: &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens: 20000, CompletionTokens: 100, TotalTokens: 20100,
			CachedTokensReported: false,
		},
	}, firstLog)
	require.NoError(t, err)
	require.NotNil(t, refreshed.PromptCachedTokensReported)
	require.True(t, *refreshed.PromptCachedTokensReported)

	// Paired update: earlier positive cached read (15000, true) must NOT be zeroed by a late write-only refresh,
	// whereas a late authoritative explicit zero (nil PromptTokensDetails, CachedTokensReported=true) MUST reset it to 0.
	reqPaired, execPaired, _ := f.seedTurn(seedTurnSpec{
		sessionID: "refresh-paired", channelID: ch.ID, createdAt: base, latencyMs: &lat,
		selection: &objects.RequestExecutionSelection{KeyRef: "key-P"},
		skipUsage: true,
	})
	posLog, err := usageSvc.CreateUsageLog(f.setup, CreateUsageLogParams{
		RequestID: reqPaired.ID, ExecutionID: execPaired.ID, ProjectID: f.proj1.ID,
		ChannelID: ch.ID, ActualModelID: "claude-sonnet-4", Source: usagelog.SourceAPI, Format: "anthropic/messages",
		APIKeyID: &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens: 20000, CompletionTokens: 100, TotalTokens: 20100,
			CachedTokensReported: true,
			PromptTokensDetails:  &llm.PromptTokensDetails{CachedTokens: 15000},
		},
	})
	require.NoError(t, err)
	writeOnlyRefresh, err := usageSvc.saveUsageLog(f.setup, CreateUsageLogParams{
		RequestID: reqPaired.ID, ExecutionID: execPaired.ID, ProjectID: f.proj1.ID,
		ChannelID: ch.ID, ActualModelID: "claude-sonnet-4", Source: usagelog.SourceAPI, Format: "anthropic/messages",
		APIKeyID: &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens: 20000, CompletionTokens: 100, TotalTokens: 20100,
			CachedTokensReported: false,
			PromptTokensDetails:  &llm.PromptTokensDetails{CachedTokens: 0, WriteCachedTokens: 500},
		},
	}, posLog)
	require.NoError(t, err)
	require.Equal(t, int64(15000), writeOnlyRefresh.PromptCachedTokens)
	require.True(t, *writeOnlyRefresh.PromptCachedTokensReported)

	explicitZeroRefresh, err := usageSvc.saveUsageLog(f.setup, CreateUsageLogParams{
		RequestID: reqPaired.ID, ExecutionID: execPaired.ID, ProjectID: f.proj1.ID,
		ChannelID: ch.ID, ActualModelID: "claude-sonnet-4", Source: usagelog.SourceAPI, Format: "openai/chat_completions",
		APIKeyID: &f.key1.ID,
		Usage: &llm.Usage{
			PromptTokens: 20000, CompletionTokens: 100, TotalTokens: 20100,
			CachedTokensReported: true,
		},
	}, writeOnlyRefresh)
	require.NoError(t, err)
	require.Equal(t, int64(0), explicitZeroRefresh.PromptCachedTokens)
	require.True(t, *explicitZeroRefresh.PromptCachedTokensReported)

	// BudgetCharge.UsageCachedTokensReported round-trips through Ent even though llm.Usage.CachedTokensReported is json:"-".
	charge := f.db.BudgetCharge.Create().
		SetProjectID(f.proj1.ID).SetExecutionID(execRefresh.ID).SetRequestID(reqRefresh.ID).
		SetKeyID(f.key1.ID).SetKeyAccountID(1).SetEstimate(100).
		SetKeyVersions(map[budget.Period]int64{}).SetGroupVersions(map[budget.Period]int64{}).
		SetStatus(budgetcharge.StatusUnknown).SetCheckAfter(nowUTC).
		SetUsage(&llm.Usage{PromptTokens: 20000, CompletionTokens: 100, TotalTokens: 20100, CachedTokensReported: true}).
		SetUsageCachedTokensReported(true).
		SaveX(f.setup)
	reloadedCharge := f.db.BudgetCharge.GetX(f.setup, charge.ID)
	require.NotNil(t, reloadedCharge.Usage)
	require.False(t, reloadedCharge.Usage.CachedTokensReported)
	require.NotNil(t, reloadedCharge.UsageCachedTokensReported)
	require.True(t, *reloadedCharge.UsageCachedTokensReported)
}

func TestChannelCacheRetention_HardDeletedSnapshotProjectIsolation(t *testing.T) {
	f := newRetentionTestFixture(t)
	const hardDeletedChannelID = 8888

	winStart := f.now.Add(-4 * time.Hour)
	winEnd := f.now
	at := winStart.Add(30 * time.Minute)

	// Project 1 has usage on a hard-deleted channel WITHOUT any session or execution snapshot in proj1.
	req1 := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(hardDeletedChannelID).
		SetSource(request.SourceAPI).SetModelID("gpt-5").SetStatus(request.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetCreatedAt(at).SetUpdatedAt(at).
		SaveX(f.setup)
	f.db.UsageLog.Create().
		SetRequestID(req1.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(hardDeletedChannelID).
		SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(20000).SetPromptCachedTokens(10000).SetCompletionTokens(50).SetTotalTokens(20050).
		SetCreatedAt(at).SetUpdatedAt(at).
		SaveX(f.setup)

	// Project 2 has an execution snapshot carrying that channel's name.
	f.seedTurn(seedTurnSpec{
		projectID: f.proj2.ID, apiKeyID: f.keyP2.ID, sessionID: "p2-s", channelID: hardDeletedChannelID, modelID: "gpt-5",
		createdAt: at, promptTokens: 20000, cachedTokens: 10000,
		selection: &objects.RequestExecutionSelection{ChannelName: "Project2PrivateName", KeyRef: "k2"},
	})

	// Project 1 service account MUST NOT receive Project 2's channel name snapshot.
	saCtx1 := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)
	res1, err := f.svc.QueryStats(saCtx1, &ChannelModelCacheRetentionFilter{StartTime: &winStart, EndTime: &winEnd})
	require.NoError(t, err)
	require.Len(t, res1.Items, 1)
	require.True(t, res1.Items[0].ChannelDeleted)
	require.Nil(t, res1.Items[0].ChannelName)
}

func TestChannelCacheRetention_CrossBoundaryUsageExecutionOrderAndAmbiguity(t *testing.T) {
	f := newRetentionTestFixture(t)
	chA := f.newChannel("ChA", channel.TypeOpenai, channel.StatusEnabled, "https://a.example.com", "https://int-a", nil)
	chB := f.newChannel("ChB", channel.TypeOpenai, channel.StatusEnabled, "https://b.example.com", "https://int-b", nil)
	lat := int64(1000)

	// 1. Overlapping cross-boundary turns:
	//    P completes at 11:40, A starts at 11:50 and persists usage at 12:01, B starts at 11:55 and persists usage at 11:56.
	//    Querying [12:00, 13:00) MUST still fetch P (< 11:50) and pair P -> A!
	win1Start := f.now.Add(-2 * time.Hour)
	win2Start := f.now.Add(-1 * time.Hour)
	win2End := f.now

	f.seedTurn(seedTurnSpec{
		sessionID: "cross-usage", channelID: chA.ID, modelID: "gpt-5",
		createdAt: win2Start.Add(-20 * time.Minute), latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	reqCross, execCross, _ := f.seedTurn(seedTurnSpec{
		sessionID: "cross-usage", channelID: chA.ID, modelID: "gpt-5",
		createdAt: win2Start.Add(-10 * time.Minute), latencyMs: &lat,
		selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
		skipUsage: true,
	})
	f.db.UsageLog.Create().
		SetRequestID(reqCross.ID).SetExecutionID(execCross.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).
		SetChannelID(chA.ID).SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(21000).SetPromptCachedTokens(18000).SetPromptCachedTokensReported(true).
		SetCompletionTokens(100).SetTotalTokens(21100).
		SetCreatedAt(win2Start.Add(1 * time.Minute)).SetUpdatedAt(win2Start.Add(1 * time.Minute)).
		SaveX(f.setup)
	// B's request is created BEFORE A (11:49), while B's execution runs AFTER A (11:55) and finishes at 11:56 on chB.
	// Unifying cutoff, intermediate range, and prior lookup on execution.CreatedAt ensures B does NOT shadow P (< 11:50)!
	reqCrossB := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(chB.ID).
		SetClientSessionID("cross-usage").SetSource(request.SourceAPI).SetModelID("gpt-5").
		SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetCreatedAt(win2Start.Add(-11 * time.Minute)).SetUpdatedAt(win2Start.Add(-11 * time.Minute)).
		SaveX(f.setup)
	execCrossB := f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(reqCrossB.ID).SetChannelID(chB.ID).
		SetModelID("gpt-5").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetBillingDispatched(true).
		SetCreatedAt(win2Start.Add(-5 * time.Minute)).SetUpdatedAt(win2Start.Add(-5 * time.Minute)).
		SetMetricsLatencyMs(lat).
		SetSelection(&objects.RequestExecutionSelection{KeyRef: "kB", Dispatch: objects.RequestExecutionDispatchStarted}).
		SaveX(f.setup)
	f.db.Request.UpdateOneID(reqCrossB.ID).SetResultExecutionID(execCrossB.ID).ExecX(f.setup)
	f.db.UsageLog.Create().
		SetRequestID(reqCrossB.ID).SetExecutionID(execCrossB.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).
		SetChannelID(chB.ID).SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(20500).SetPromptCachedTokens(15000).SetPromptCachedTokensReported(true).
		SetCompletionTokens(100).SetTotalTokens(20600).
		SetCreatedAt(win2Start.Add(-4 * time.Minute)).SetUpdatedAt(win2Start.Add(-4 * time.Minute)).
		SaveX(f.setup)

	// 2. Execution order differs from request creation order: reqB created BEFORE reqA1,
	// but execB runs BETWEEN execA1 and execA2 -> must break A1 -> A2 pairing!
	tBase := win2Start.Add(10 * time.Minute)
	reqB := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(chB.ID).
		SetClientSessionID("reordered-exec").SetSource(request.SourceAPI).SetModelID("gpt-5").
		SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetCreatedAt(tBase.Add(-5 * time.Minute)).SetUpdatedAt(tBase.Add(-5 * time.Minute)).
		SaveX(f.setup)
	execB := f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(reqB.ID).SetChannelID(chB.ID).
		SetModelID("gpt-5").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetBillingDispatched(true).
		SetCreatedAt(tBase.Add(400 * time.Second)).SetUpdatedAt(tBase.Add(400 * time.Second)).
		SetMetricsLatencyMs(lat).
		SetSelection(&objects.RequestExecutionSelection{KeyRef: "kB", Dispatch: objects.RequestExecutionDispatchStarted}).
		SaveX(f.setup)
	f.db.Request.UpdateOneID(reqB.ID).SetResultExecutionID(execB.ID).ExecX(f.setup)
	f.db.UsageLog.Create().
		SetRequestID(reqB.ID).SetExecutionID(execB.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).
		SetChannelID(chB.ID).SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(20500).SetPromptCachedTokens(15000).SetPromptCachedTokensReported(true).
		SetCompletionTokens(100).SetTotalTokens(20600).
		SetCreatedAt(tBase.Add(401 * time.Second)).SetUpdatedAt(tBase.Add(401 * time.Second)).
		SaveX(f.setup)

	f.seedTurn(seedTurnSpec{
		sessionID: "reordered-exec", channelID: chA.ID, modelID: "gpt-5",
		createdAt: tBase, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	f.seedTurn(seedTurnSpec{
		sessionID: "reordered-exec", channelID: chA.ID, modelID: "gpt-5",
		createdAt: tBase.Add(900 * time.Second), latencyMs: &lat,
		promptTokens: 22000, cachedTokens: 19000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})

	// 3. Competing executions on same (channel, model) with 1 legacy usage (ExecutionID=nil) -> refused!
	f.seedTurn(seedTurnSpec{
		sessionID: "legacy-competing", channelID: chA.ID, modelID: "gpt-5",
		createdAt: tBase, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	reqComp := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(chA.ID).
		SetClientSessionID("legacy-competing").SetSource(request.SourceAPI).SetModelID("gpt-5").
		SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetCreatedAt(tBase.Add(500 * time.Second)).SetUpdatedAt(tBase.Add(500 * time.Second)).
		SaveX(f.setup)
	f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(reqComp.ID).SetChannelID(chA.ID).
		SetModelID("gpt-5").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusFailed).
		SetRetryDecision("same_channel").SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetCreatedAt(tBase.Add(500 * time.Second)).SetUpdatedAt(tBase.Add(500 * time.Second)).
		SaveX(f.setup)
	execCompWin := f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(reqComp.ID).SetChannelID(chA.ID).
		SetModelID("gpt-5").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetBillingDispatched(true).
		SetCreatedAt(tBase.Add(502 * time.Second)).SetUpdatedAt(tBase.Add(502 * time.Second)).
		SetMetricsLatencyMs(lat).
		SetSelection(&objects.RequestExecutionSelection{KeyRef: "kA", Dispatch: objects.RequestExecutionDispatchStarted}).
		SaveX(f.setup)
	f.db.Request.UpdateOneID(reqComp.ID).SetResultExecutionID(execCompWin.ID).ExecX(f.setup)
	f.db.UsageLog.Create().
		SetRequestID(reqComp.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID). // ExecutionID nil!
		SetChannelID(chA.ID).SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(21000).SetPromptCachedTokens(19000).SetPromptCachedTokensReported(true).
		SetCompletionTokens(100).SetTotalTokens(21100).
		SetCreatedAt(tBase.Add(503 * time.Second)).SetUpdatedAt(tBase.Add(503 * time.Second)).
		SaveX(f.setup)

	// 4. Corrupt token row (cached > prompt) on its own separate request (so reqComp has exactly 1 legacy usage,
	//    genuinely exercising the competing-execution guard above) must be excluded from full agg & continuation.
	reqCorrupt := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(chA.ID).
		SetSource(request.SourceAPI).SetModelID("gpt-5").SetStatus(request.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetCreatedAt(tBase.Add(600 * time.Second)).SetUpdatedAt(tBase.Add(600 * time.Second)).
		SaveX(f.setup)
	f.db.UsageLog.Create().
		SetRequestID(reqCorrupt.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).
		SetChannelID(chA.ID).SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(100).SetPromptCachedTokens(500).SetCompletionTokens(10).SetTotalTokens(110).
		SetCreatedAt(tBase.Add(600 * time.Second)).SetUpdatedAt(tBase.Add(600 * time.Second)).
		SaveX(f.setup)

	// 5. Legacy request without result_execution_id: earlier unique completed winner + trailing failed attempt
	//    MUST still select the unique completed winner (not shadowed by the trailing failed execution).
	f.seedTurn(seedTurnSpec{
		sessionID: "legacy-unique-winner", channelID: chA.ID, modelID: "gpt-5",
		createdAt: tBase, latencyMs: &lat,
		promptTokens: 20000, cachedTokens: 15000, cachedReported: lo.ToPtr(true),
		selection: &objects.RequestExecutionSelection{KeyRef: "kA"},
	})
	reqLegacyWin := f.db.Request.Create().
		SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).SetChannelID(chA.ID).
		SetClientSessionID("legacy-unique-winner").SetSource(request.SourceAPI).SetModelID("gpt-5").
		SetStatus(request.StatusCompleted).SetRequestBody(objects.JSONRawMessage(`{}`)).
		SetCreatedAt(tBase.Add(700 * time.Second)).SetUpdatedAt(tBase.Add(700 * time.Second)).
		SaveX(f.setup) // ResultExecutionID intentionally nil!
	execLegacyWin := f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(reqLegacyWin.ID).SetChannelID(chA.ID).
		SetModelID("gpt-5").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusCompleted).
		SetRequestBody(objects.JSONRawMessage(`{}`)).SetBillingDispatched(true).
		SetCreatedAt(tBase.Add(700 * time.Second)).SetUpdatedAt(tBase.Add(700 * time.Second)).
		SetMetricsLatencyMs(lat).
		SetSelection(&objects.RequestExecutionSelection{KeyRef: "kA", Dispatch: objects.RequestExecutionDispatchStarted}).
		SaveX(f.setup)
	// Trailing failed/hedge_lost attempt with higher ID must NOT shadow execLegacyWin.
	f.db.RequestExecution.Create().
		SetProjectID(f.proj1.ID).SetRequestID(reqLegacyWin.ID).SetChannelID(chA.ID).
		SetModelID("gpt-5").SetFormat("openai/chat_completions").SetStatus(requestexecution.StatusFailed).
		SetRetryDecision("hedge_lost").SetRequestBody(objects.JSONRawMessage(`{}`)).SetBillingDispatched(true).
		SetCreatedAt(tBase.Add(701 * time.Second)).SetUpdatedAt(tBase.Add(701 * time.Second)).
		SetSelection(&objects.RequestExecutionSelection{KeyRef: "kA", Dispatch: objects.RequestExecutionDispatchStarted}).
		SaveX(f.setup)
	f.db.UsageLog.Create().
		SetRequestID(reqLegacyWin.ID).SetExecutionID(execLegacyWin.ID).SetProjectID(f.proj1.ID).SetAPIKeyID(f.key1.ID).
		SetChannelID(chA.ID).SetModelID("gpt-5").SetSource(usagelog.SourceAPI).SetFormat("openai/chat_completions").
		SetPromptTokens(21500).SetPromptCachedTokens(19500).SetPromptCachedTokensReported(true).
		SetCompletionTokens(100).SetTotalTokens(21600).
		SetCreatedAt(tBase.Add(702 * time.Second)).SetUpdatedAt(tBase.Add(702 * time.Second)).
		SaveX(f.setup)

	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)

	// Window 1 [win1Start, win2Start): cross-boundary turn A must NOT emit a sample here.
	res1, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime:  &win1Start,
		EndTime:    &win2Start,
		ChannelIDs: []objects.GUID{{ID: chA.ID, Type: ent.TypeChannel}},
	})
	require.NoError(t, err)
	require.Len(t, res1.Items, 1)
	require.Equal(t, 0, res1.Items[0].ValidSampleCount)

	// Window 2 [win2Start, win2End): cross-boundary P->A AND legacy-unique-winner emit valid samples (2 total);
	// reordered-exec is broken by B, legacy-competing is refused, corrupt token row excluded.
	res2, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{
		StartTime:  &win2Start,
		EndTime:    &win2End,
		ChannelIDs: []objects.GUID{{ID: chA.ID, Type: ent.TypeChannel}},
	})
	require.NoError(t, err)
	require.Len(t, res2.Items, 1)
	require.Equal(t, 2, res2.Items[0].ValidSampleCount)
	require.NotNil(t, res2.Items[0].AvgCacheHitRate)
	require.LessOrEqual(t, *res2.Items[0].AvgCacheHitRate, 1.0)
	// 7 valid usage rows on chA in window 2 (reqCross + A1 + A2 + legacy-competing x2 + legacy-unique-winner x2), corrupt row excluded.
	require.Equal(t, 7, res2.Items[0].RequestCount)
}

func TestChannelCacheRetention_AuthzOrderInputValidationAndRealCacheHit(t *testing.T) {
	f := newRetentionTestFixture(t)
	ch := f.newChannel("ChCache", channel.TypeOpenai, channel.StatusEnabled, "https://cache.example.com", "https://int-cache", []string{"tier1"})
	saCtx := f.serviceAccountCtx(f.proj1.ID, scopes.ScopeReadRequests, scopes.ScopeReadChannels)

	// Personal API key with malformed projectID must get FORBIDDEN (authz before input parse).
	personalKey := f.db.APIKey.Create().
		SetUserID(f.owner.ID).SetProjectID(f.proj1.ID).SetKey("ah-pers-order").SetName("pers-order").
		SetType(apikey.TypePersonal).SetStatus(apikey.StatusEnabled).
		SetScopes([]string{string(scopes.ScopeReadRequests), string(scopes.ScopeReadChannels)}).
		SaveX(f.setup)
	personalCtx, err := authz.WithPrincipal(contexts.WithAPIKey(ent.NewContext(context.Background(), f.db), personalKey), authz.Principal{Type: authz.PrincipalTypeAPIKey, APIKeyID: &personalKey.ID})
	require.NoError(t, err)
	_, err = f.svc.QueryStats(personalCtx, &ChannelModelCacheRetentionFilter{
		ProjectID: &objects.GUID{ID: -1, Type: ent.TypeChannel},
	})
	require.Error(t, err)
	coded, ok := xerrors.IsCodedError(err)
	require.True(t, ok)
	require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)

	// Bare websiteHosts with path or port must be rejected; trimmed channelTags must match.
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{WebsiteHosts: []string{"foo/bar"}})
	require.Error(t, err)
	_, err = f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{WebsiteHosts: []string{"example.com:8443"}})
	require.Error(t, err)

	// Seed 1 row and query with default omitted window (minute-aligned).
	f.seedTurn(seedTurnSpec{sessionID: "c1", channelID: ch.ID, modelID: "gpt-5", createdAt: f.now.Add(-10 * time.Minute), promptTokens: 20000, cachedTokens: 10000})
	res1, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{ChannelTags: []string{" tier1 "}})
	require.NoError(t, err)
	require.Len(t, res1.Items, 1)
	require.Equal(t, 1, res1.Items[0].RequestCount)

	// Advance clock by 20s within the same minute and mutate DB -> cache hit must return previous RequestCount=1.
	f.svc.now = func() time.Time { return f.now.Add(20 * time.Second) }
	f.seedTurn(seedTurnSpec{sessionID: "c2", channelID: ch.ID, modelID: "gpt-5", createdAt: f.now.Add(-5 * time.Minute), promptTokens: 20000, cachedTokens: 10000})
	res2, err := f.svc.QueryStats(saCtx, &ChannelModelCacheRetentionFilter{ChannelTags: []string{"tier1"}})
	require.NoError(t, err)
	require.Len(t, res2.Items, 1)
	require.Equal(t, 1, res2.Items[0].RequestCount)
}

func TestRetentionFlight_CallerCancellationIsolation(t *testing.T) {
	var flight retentionFlight
	started := make(chan struct{})
	release := make(chan struct{})

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()

	errA := make(chan error, 1)
	go func() {
		_, err := flight.do(ctxA, "k1", func(sharedCtx context.Context) (*channelCacheRetentionCacheEntry, error) {
			close(started)
			select {
			case <-release:
				return &channelCacheRetentionCacheEntry{PartialRawCoverage: true}, nil
			case <-sharedCtx.Done():
				return nil, sharedCtx.Err()
			}
		})
		errA <- err
	}()

	<-started
	resB := make(chan *channelCacheRetentionCacheEntry, 1)
	errB := make(chan error, 1)
	go func() {
		entry, err := flight.do(t.Context(), "k1", func(context.Context) (*channelCacheRetentionCacheEntry, error) {
			t.Error("second caller should share in-flight call")
			return nil, nil
		})
		resB <- entry
		errB <- err
	}()

	// Deterministically wait until caller B has joined the in-flight call before canceling caller A.
	require.Eventually(t, func() bool {
		flight.mu.Lock()
		defer flight.mu.Unlock()
		c := flight.calls["k1"]
		return c != nil && c.waiters == 2
	}, time.Second, time.Millisecond)
	cancelA()
	require.ErrorIs(t, <-errA, context.Canceled)

	close(release)
	require.NoError(t, <-errB)
	gotB := <-resB
	require.NotNil(t, gotB)
	require.True(t, gotB.PartialRawCoverage)
}
