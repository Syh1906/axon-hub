package biz

import (
	"context"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/channelupstreamstatus"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz/upstream"
)

type upstreamRefreshMode uint8

const (
	refreshExplicitKey upstreamRefreshMode = iota
	refreshAssignedKey
	refreshRatesOnly
)

func (svc *ChannelService) refreshChannelUpstream(ctx context.Context, id int, force, includeDisabled bool, mode upstreamRefreshMode, keyRef string) (*objects.ChannelUpstreamState, bool, error) {
	svc.upstreamRefreshOnce.Do(func() {
		for i := range svc.upstreamRefreshLocks {
			svc.upstreamRefreshLocks[i] = make(chan struct{}, 1)
		}
	})
	lock := svc.upstreamRefreshLocks[uint(id)%uint(len(svc.upstreamRefreshLocks))]
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	ch, err := svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
	if err != nil {
		return nil, false, err
	}
	state, err := svc.upstreamState(ctx, ch)
	if err != nil {
		return nil, false, err
	}
	if keyRef != "" {
		key, exists := lo.Find(state.Keys, func(key *objects.ChannelUpstreamKeyState) bool { return key.KeyRef == keyRef })
		if mode == refreshAssignedKey && (!exists || key.Disabled || ch.UpstreamCredentials.Account(key.AccountRef) == nil) {
			return state, false, nil
		}
		if !exists {
			return nil, false, fmt.Errorf("upstream key no longer exists in channel")
		}
	}
	if (!state.Settings.Enabled && !includeDisabled) || ch.Status == channel.StatusArchived {
		return state, false, nil
	}
	keys := make(map[string]string)
	for _, key := range ch.Credentials.GetAllAPIKeys() {
		keys[upstream.KeyRef(key)] = key
	}
	client, err := svc.upstreamClient(ch)
	if err != nil {
		return nil, false, err
	}
	sessions := make(map[string]*upstream.Session)
	refreshed := false
	var latestChannel *ent.Channel
	for _, item := range state.Keys {
		if (keyRef != "" && item.KeyRef != keyRef) || (item.Disabled && keyRef == "") {
			continue
		}
		now := time.Now()
		account := ch.UpstreamCredentials.Account(item.AccountRef)
		accountState := objects.UpstreamQuerySuccess
		if item.Snapshot.AccountErrorCode != "" {
			accountState = upstream.ErrorState(&upstream.QueryError{Code: item.Snapshot.AccountErrorCode})
		}
		var nextAccountCheck *time.Time
		if item.Snapshot.AccountCheckedAt != nil {
			nextAccountCheck = lo.ToPtr(item.Snapshot.AccountCheckedAt.Add(time.Duration(state.Settings.RefreshIntervalMinutes) * time.Minute))
		}
		accountDue := mode != refreshRatesOnly && account != nil && account.Provider == objects.UpstreamProviderNewAPI && account.AccountToken != "" &&
			upstream.Due(accountState, nextAccountCheck, force, now)
		if !includeDisabled && !accountDue && item.Snapshot.BalanceState == objects.UpstreamQueryUnsupported && item.Snapshot.RateState == objects.UpstreamQueryUnsupported {
			continue
		}
		balanceDue := mode != refreshRatesOnly && upstream.Due(item.Snapshot.BalanceState, item.Snapshot.NextBalanceCheckAt, force, now)
		rateDue := upstream.Due(item.Snapshot.RateState, item.Snapshot.NextRateCheckAt, force, now)
		if !balanceDue && !rateDue && !accountDue {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, refreshed, err
		}
		// 外部查询共享单 Key 总预算；保留父请求的时间用于独立保存结果。
		queryCtx, cancel := upstreamQueryContext(ctx)
		if queryCtx.Err() != nil {
			cancel()
			return nil, refreshed, context.DeadlineExceeded
		}
		session := sessions[item.AccountRef]
		queryAccount := account
		if !accountDue && !rateDue {
			queryAccount = nil
		}
		if session == nil || (queryAccount != nil && queryAccount.AccountToken != "" && session.AccountCheckedAt == nil) {
			provider := state.Provider
			if account != nil {
				provider = account.Provider
			}
			session = client.NewSession(provider, queryAccount)
			sessions[item.AccountRef] = session
		}
		snapshot := session.Query(queryCtx, keys[item.KeyRef], item.Snapshot, balanceDue, rateDue, time.Duration(state.Settings.RefreshIntervalMinutes)*time.Minute)
		cancel()
		var saved bool
		latestChannel, saved, err = svc.saveCurrentUpstreamSnapshot(ctx, ch, item.KeyRef, snapshot)
		if err != nil {
			return nil, refreshed, err
		}
		if latestChannel.Settings.UpstreamSettings().ManagementURLRevision != state.Settings.ManagementURLRevision {
			refreshed = false
			break
		}
		refreshed = refreshed || saved
	}
	if latestChannel == nil {
		return state, false, nil
	}
	state, err = svc.upstreamState(ctx, latestChannel)
	return state, refreshed, err
}

func (svc *ChannelService) saveCurrentUpstreamSnapshot(ctx context.Context, queried *ent.Channel, keyRef string, snapshot *objects.UpstreamKeySnapshot) (*ent.Channel, bool, error) {
	var current *ent.Channel
	var saved bool
	// 上游返回后才锁定渠道，使地址修改和快照写入按数据库中的提交顺序生效。
	err := svc.RunInTransaction(ctx, func(ctx context.Context) error {
		db := svc.entFromContext(ctx)
		query := db.Channel.Query().Where(channel.IDEQ(queried.ID))
		if db.Driver().Dialect() != dialect.SQLite {
			query.Unique(false).Modify(func(q *sql.Selector) { q.ForUpdate() })
		}
		var err error
		current, err = authz.RunWithScopeDecision(ctx, scopes.ScopeWriteChannels, query.Only)
		if err != nil {
			return err
		}
		if upstreamConfigFingerprint(current, keyRef) != upstreamConfigFingerprint(queried, keyRef) {
			return nil
		}
		current, err = svc.ensureDefaultUpstreamAccount(ctx, current, snapshot, keyRef)
		if err != nil {
			return fmt.Errorf("initialize default upstream account: %w", err)
		}
		err = db.ChannelUpstreamStatus.Create().SetChannelID(current.ID).SetKeyFingerprint(keyRef).
			SetConfigFingerprint(upstreamConfigFingerprint(current, keyRef)).SetSnapshot(snapshot).
			OnConflictColumns(channelupstreamstatus.FieldChannelID, channelupstreamstatus.FieldKeyFingerprint).
			UpdateNewValues().Exec(ctx)
		if err != nil {
			return fmt.Errorf("save upstream snapshot: %w", err)
		}
		saved = true
		return nil
	})
	return current, saved, err
}

func (svc *ChannelService) RefreshChannelUpstreams(ctx context.Context, ids []int, force, includeDisabled bool, keyRef *string, assignedOnly bool) (*objects.RefreshChannelUpstreamsResult, error) {
	if err := authz.RequireScope(ctx, scopes.ScopeWriteChannels); err != nil {
		return nil, err
	}
	if len(ids) != 1 || keyRef == nil || *keyRef == "" {
		return nil, fmt.Errorf("refresh requires exactly one channel and one key reference")
	}
	result := &objects.RefreshChannelUpstreamsResult{Channels: []*objects.ChannelUpstreamState{}}
	ref := *keyRef
	mode := refreshExplicitKey
	if assignedOnly {
		mode = refreshAssignedKey
	}
	for _, id := range lo.Uniq(ids) {
		state, refreshed, err := svc.refreshChannelUpstream(ctx, id, force, includeDisabled, mode, ref)
		if err != nil {
			return nil, err
		}
		result.Channels = append(result.Channels, state)
		if !refreshed {
			result.Skipped++
			continue
		}
		result.Refreshed++
		for _, key := range state.Keys {
			if key.KeyRef != ref {
				continue
			}
			snapshot := key.Snapshot
			rateFailed := snapshot.RateState == objects.UpstreamQueryError || snapshot.RateState == objects.UpstreamQueryUnmatched ||
				(snapshot.RateState == objects.UpstreamQueryAuthRequired && snapshot.RateErrorCode != "ACCOUNT_NOT_CONNECTED")
			if snapshot.BalanceState == objects.UpstreamQueryError || snapshot.BalanceState == objects.UpstreamQueryAuthRequired || rateFailed || snapshot.AccountErrorCode != "" {
				result.Failed++
				break
			}
		}
	}
	return result, nil
}

func upstreamQueryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(upstream.RefreshTimeout)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Add(-2*time.Second).Before(deadline) {
		deadline = parentDeadline.Add(-2 * time.Second)
	}
	return context.WithDeadline(ctx, deadline)
}

func (svc *ChannelService) syncUpstreamRates(ctx context.Context) {
	ctx = authz.WithSystemBypass(ctx, "channel-upstream-rate-sync")
	channels, err := svc.entFromContext(ctx).Channel.Query().Where(channel.StatusEQ(channel.StatusEnabled)).All(ctx)
	if err != nil {
		log.Warn(ctx, "load channels for upstream rate sync", log.Cause(err))
		return
	}
	for _, ch := range channels {
		settings := ch.Settings.UpstreamSettings()
		if !settings.Enabled || settings.CostMode != objects.ChannelCostModeUpstream {
			continue
		}
		if _, _, err := svc.refreshChannelUpstream(ctx, ch.ID, false, false, refreshRatesOnly, ""); err != nil {
			log.Warn(ctx, "sync channel upstream rate", log.Int("channel_id", ch.ID), log.Cause(err))
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func loadRequestUpstreamSnapshot(ctx context.Context, db *ent.Client, ch *ent.Channel, keyRef string) (*objects.UpstreamKeySnapshot, error) {
	return authz.RunAsHost(ctx, db, "request-selected-key-upstream-status", func(ctx context.Context) (*objects.UpstreamKeySnapshot, error) {
		row, err := db.ChannelUpstreamStatus.Query().Where(channelupstreamstatus.ChannelID(ch.ID), channelupstreamstatus.KeyFingerprint(keyRef), channelupstreamstatus.ConfigFingerprint(upstreamConfigFingerprint(ch, keyRef))).Only(ctx)
		if ent.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return row.Snapshot, nil
	})
}
