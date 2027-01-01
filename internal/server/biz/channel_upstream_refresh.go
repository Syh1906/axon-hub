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

type upstreamChecks struct{ balance, rate, account bool }

type upstreamFlight struct {
	done                   chan struct{}
	force, includeDisabled bool
	mode                   upstreamRefreshMode
	keyRef                 string
	channelVersion         time.Time
	result                 *objects.RefreshChannelUpstreamsResult
}

func (checks upstreamChecks) any() bool {
	return checks.balance || checks.rate || checks.account
}

// 列表是否发起刷新与实际执行共用同一套到期判断，包含独立的账号认证状态。
func upstreamChecksDue(snapshot *objects.UpstreamKeySnapshot, account *objects.UpstreamAccountCredentials, settings objects.ChannelUpstreamSettings, mode upstreamRefreshMode, force, includeDisabled bool, now time.Time) upstreamChecks {
	var checks upstreamChecks
	if mode != refreshRatesOnly && account != nil && account.Provider == objects.UpstreamProviderNewAPI && account.AccountToken != "" {
		state := objects.UpstreamQuerySuccess
		if snapshot.AccountErrorCode != "" {
			state = upstream.ErrorState(&upstream.QueryError{Code: snapshot.AccountErrorCode})
		}
		var next *time.Time
		if snapshot.AccountCheckedAt != nil {
			next = lo.ToPtr(snapshot.AccountCheckedAt.Add(time.Duration(settings.RefreshIntervalMinutes) * time.Minute))
		}
		checks.account = upstream.Due(state, next, force, now)
	}
	if !includeDisabled && !(force && mode == refreshAssignedKey) && !checks.account &&
		snapshot.BalanceState == objects.UpstreamQueryUnsupported && snapshot.RateState == objects.UpstreamQueryUnsupported {
		return checks
	}
	checks.balance = mode != refreshRatesOnly && upstream.Due(snapshot.BalanceState, snapshot.NextBalanceCheckAt, force, now)
	checks.rate = upstream.Due(snapshot.RateState, snapshot.NextRateCheckAt, force, now)
	return checks
}

func (svc *ChannelService) refreshChannelUpstream(ctx context.Context, id int, force, includeDisabled bool, mode upstreamRefreshMode, keyRef string) (*objects.ChannelUpstreamState, bool, error) {
	result, err := svc.upstreamRefreshResult(ctx, id, force, includeDisabled, mode, keyRef)
	if err != nil {
		return nil, false, err
	}
	return result.Channels[0], result.Refreshed > 0, nil
}

func (svc *ChannelService) runUpstreamRefresh(ctx context.Context, id int, flight *upstreamFlight, result *objects.RefreshChannelUpstreamsResult) (*objects.ChannelUpstreamState, bool, error) {
	force, includeDisabled, mode, keyRef := flight.force, flight.includeDisabled, flight.mode, flight.keyRef
	ch, err := svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
	if err != nil {
		return nil, false, err
	}
	flight.channelVersion = ch.UpdatedAt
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
	if mode == refreshRatesOnly && (ch.Status != channel.StatusEnabled || state.Settings.CostMode != objects.ChannelCostModeUpstream) {
		return state, false, nil
	}
	if mode == refreshAssignedKey && !force && !includeDisabled && !state.RefreshDue {
		return state, false, nil
	}
	keys := make(map[string]string)
	for _, key := range ch.Credentials.GetAllAPIKeys() {
		keys[upstream.KeyRef(key)] = key
	}
	var client *upstream.Client
	sessions := make(map[string]*upstream.Session)
	var site *upstream.Session
	refreshed := false
	var latestChannel *ent.Channel
	for _, item := range state.Keys {
		if (keyRef != "" && item.KeyRef != keyRef) || (item.Disabled && keyRef == "") {
			continue
		}
		account := ch.UpstreamCredentials.Account(item.AccountRef)
		if mode == refreshAssignedKey && (item.Disabled || account == nil) {
			continue
		}
		checks := upstreamChecksDue(item.Snapshot, account, state.Settings, mode, force, includeDisabled, time.Now())
		if !checks.any() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, refreshed, err
		}
		if mode == refreshAssignedKey && latestChannel != nil {
			// 上一把 Key 写入时已重新读取渠道。配置有变或剩余时间不足时，交给独立请求复核和执行。
			deadline, limited := ctx.Deadline()
			if !latestChannel.UpdatedAt.Equal(ch.UpdatedAt) || (limited && time.Until(deadline) < upstream.RefreshTimeout+2*time.Second) {
				result.RemainingKeyRefs = append(result.RemainingKeyRefs, item.KeyRef)
				continue
			}
		}
		if client == nil {
			client, err = svc.upstreamClient(ch)
			if err != nil {
				return nil, refreshed, err
			}
		}
		// 外部查询共享单 Key 总预算；保留父请求的时间用于独立保存结果。
		queryCtx, cancel := upstreamQueryContext(ctx)
		if queryCtx.Err() != nil {
			cancel()
			return nil, refreshed, context.DeadlineExceeded
		}
		session := sessions[item.AccountRef]
		queryAccount := account
		if !checks.account && !checks.rate {
			queryAccount = nil
		}
		if session == nil || (queryAccount != nil && queryAccount.AccountToken != "" && session.AccountCheckedAt == nil) {
			provider := state.Provider
			if account != nil {
				provider = account.Provider
			}
			session = client.NewSession(provider, queryAccount)
			session.ReuseSiteMetadata(site)
			sessions[item.AccountRef] = session
		}
		interval := time.Duration(state.Settings.RefreshIntervalMinutes) * time.Minute
		var snapshot *objects.UpstreamKeySnapshot
		if mode == refreshAssignedKey && session.Provider == objects.UpstreamProviderSub2API && checks.balance && checks.rate {
			snapshot = session.QuerySub2APIWithProgress(queryCtx, keys[item.KeyRef], item.Snapshot, interval, func(partial *objects.UpstreamKeySnapshot) {
				if _, _, saveErr := svc.saveCurrentUpstreamSnapshot(queryCtx, ch, item.KeyRef, partial); saveErr != nil {
					log.Warn(ctx, "save partial upstream snapshot", log.Int("channel_id", id), log.Cause(saveErr))
				}
			})
		} else {
			snapshot = session.Query(queryCtx, keys[item.KeyRef], item.Snapshot, checks.balance, checks.rate, interval)
		}
		cancel()
		if session.Provider == objects.UpstreamProviderNewAPI && session.Metadata != nil {
			site = session
		}
		var saved bool
		latestChannel, saved, err = svc.saveCurrentUpstreamSnapshot(ctx, ch, item.KeyRef, snapshot)
		if err != nil {
			return nil, refreshed, err
		}
		if latestChannel.Settings.UpstreamSettings().ManagementURLRevision != state.Settings.ManagementURLRevision {
			result.Superseded = true
			result.FailedKeyRefs = nil
			refreshed = false
			break
		}
		if saved && upstreamRefreshFailed(snapshot) {
			result.FailedKeyRefs = append(result.FailedKeyRefs, item.KeyRef)
		}
		refreshed = refreshed || saved
	}
	if latestChannel == nil || mode == refreshRatesOnly {
		return state, refreshed, nil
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
	mode := refreshExplicitKey
	if assignedOnly {
		mode = refreshAssignedKey
	}
	return svc.upstreamRefreshResult(ctx, ids[0], force, includeDisabled, mode, *keyRef)
}

func upstreamRefreshFailed(snapshot *objects.UpstreamKeySnapshot) bool {
	rateFailed := snapshot.RateState == objects.UpstreamQueryError || snapshot.RateState == objects.UpstreamQueryUnmatched ||
		(snapshot.RateState == objects.UpstreamQueryAuthRequired && snapshot.RateErrorCode != "ACCOUNT_NOT_CONNECTED")
	return snapshot.BalanceState == objects.UpstreamQueryError || snapshot.BalanceState == objects.UpstreamQueryAuthRequired || rateFailed || snapshot.AccountErrorCode != ""
}

func (svc *ChannelService) RefreshAssignedChannelUpstreams(ctx context.Context, id int, force, includeDisabled bool) (*objects.RefreshChannelUpstreamsResult, error) {
	if err := authz.RequireScope(ctx, scopes.ScopeWriteChannels); err != nil {
		return nil, err
	}
	return svc.upstreamRefreshResult(ctx, id, force, includeDisabled, refreshAssignedKey, "")
}

func (svc *ChannelService) upstreamRefreshResult(ctx context.Context, id int, force, includeDisabled bool, mode upstreamRefreshMode, keyRef string) (*objects.RefreshChannelUpstreamsResult, error) {
	// 同一渠道串行写快照。只有目标、参数和配置均一致时才复用刚结束的请求。
	flight := &upstreamFlight{done: make(chan struct{}), force: force, includeDisabled: includeDisabled, mode: mode, keyRef: keyRef}
	for {
		svc.upstreamRefreshMu.Lock()
		if svc.upstreamRefreshes == nil {
			svc.upstreamRefreshes = make(map[int]*upstreamFlight)
		}
		other := svc.upstreamRefreshes[id]
		if other == nil {
			svc.upstreamRefreshes[id] = flight
			svc.upstreamRefreshMu.Unlock()
			break
		}
		svc.upstreamRefreshMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-other.done:
		}
		if mode != refreshAssignedKey || other.mode != mode || other.keyRef != keyRef ||
			other.force != force || other.includeDisabled != includeDisabled || other.result == nil {
			continue
		}
		current, err := svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
		if err != nil {
			return nil, err
		}
		if current.UpdatedAt.Equal(other.channelVersion) {
			return other.result, nil
		}
	}
	defer func() {
		svc.upstreamRefreshMu.Lock()
		delete(svc.upstreamRefreshes, id)
		close(flight.done)
		svc.upstreamRefreshMu.Unlock()
	}()
	result := &objects.RefreshChannelUpstreamsResult{}
	state, refreshed, err := svc.runUpstreamRefresh(ctx, id, flight, result)
	if err != nil {
		return nil, err
	}
	result.Channels = []*objects.ChannelUpstreamState{state}
	if !refreshed {
		result.Skipped = 1
	} else {
		result.Refreshed = 1
	}
	if len(result.FailedKeyRefs) > 0 {
		result.Failed = 1
	}
	flight.result = result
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
	db := svc.entFromContext(ctx)
	channels, err := db.Channel.Query().Where(channel.StatusEQ(channel.StatusEnabled)).
		Select(channel.FieldID, channel.FieldSettings, channel.FieldBaseURL, channel.FieldCredentials, channel.FieldDisabledAPIKeys, channel.FieldUpstreamCredentials).All(ctx)
	if err != nil {
		log.Warn(ctx, "load channels for upstream rate sync", log.Cause(err))
		return
	}
	candidates := lo.Filter(channels, func(ch *ent.Channel, _ int) bool {
		settings := ch.Settings.UpstreamSettings()
		return settings.Enabled && settings.CostMode == objects.ChannelCostModeUpstream
	})
	// 定时任务批量筛选到期倍率。进入渠道锁后再核对最新配置与有效期。
	for _, batch := range lo.Chunk(candidates, 100) {
		ids := lo.Map(batch, func(ch *ent.Channel, _ int) int { return ch.ID })
		rows, err := db.ChannelUpstreamStatus.Query().Where(channelupstreamstatus.ChannelIDIn(ids...)).All(ctx)
		if err != nil {
			log.Warn(ctx, "load snapshots for upstream rate sync", log.Cause(err))
			continue
		}
		byChannel := lo.GroupBy(rows, func(row *ent.ChannelUpstreamStatus) int { return row.ChannelID })
		for _, ch := range batch {
			if ctx.Err() != nil {
				return
			}
			snapshots := currentUpstreamSnapshots(ch, byChannel[ch.ID])
			now := time.Now()
			due := lo.SomeBy(ch.Credentials.GetEnabledAPIKeys(ch.DisabledAPIKeys), func(key string) bool {
				snapshot := snapshots[upstream.KeyRef(key)]
				return snapshot == nil || upstream.Due(snapshot.RateState, snapshot.NextRateCheckAt, false, now)
			})
			if due {
				if _, _, err := svc.refreshChannelUpstream(ctx, ch.ID, false, false, refreshRatesOnly, ""); err != nil {
					log.Warn(ctx, "sync channel upstream rate", log.Int("channel_id", ch.ID), log.Cause(err))
				}
			}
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
