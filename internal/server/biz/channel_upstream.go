package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/channelupstreamstatus"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz/upstream"
)

func upstreamConfigFingerprint(ch *ent.Channel, keyRef string) string {
	accountRef := ch.Settings.KeySettingsFor(keyRef).AccountRef
	account := ch.UpstreamCredentials.Account(accountRef)
	var token string
	var accountID int
	var provider objects.UpstreamProvider
	if account != nil {
		token, accountID, provider = account.AccountToken, account.AccountID, account.Provider
	}
	config := ch.Settings.UpstreamSettings()
	data, _ := json.Marshal(struct {
		BaseURL               string
		AccountRef            string
		Token                 string
		AccountID             int
		Provider              objects.UpstreamProvider
		NewAPIManagementURL   string `json:",omitempty"`
		ManagementURLRevision int    `json:",omitempty"`
	}{ch.BaseURL, accountRef, token, accountID, provider, config.NewAPIManagementURL, config.ManagementURLRevision})
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func channelManualMultiplier(ch *ent.Channel) decimal.Decimal {
	if ch.Settings != nil && ch.Settings.ModelPriceMultiplier != nil {
		return *ch.Settings.ModelPriceMultiplier
	}
	return decimal.NewFromInt(1)
}

// RequestUpstreamProvider 按本次执行的计价快照、关联账号或本地探测记录识别上游。
func (svc *ChannelService) RequestUpstreamProvider(ctx context.Context, ch *ent.Channel, price *objects.RequestCostSnapshot) objects.UpstreamProvider {
	if provider := price.Applied.Provider; provider != "" && provider != objects.UpstreamProviderUnknown {
		return provider
	}
	if ch == nil || price.KeyRef == "" {
		return objects.UpstreamProviderUnknown
	}
	ref := ch.Settings.KeySettingsFor(price.KeyRef).AccountRef
	account := ch.UpstreamCredentials.Account(ref)
	if ref != "" && account != nil && !account.AutoCreated && account.Provider != "" && account.Provider != objects.UpstreamProviderUnknown {
		return account.Provider
	}
	settings := ch.Settings.UpstreamSettings()
	if settings.CostMode != objects.ChannelCostModeManual || !settings.Enabled && (ch.UpstreamCredentials == nil || len(ch.UpstreamCredentials.Accounts) == 0) {
		return objects.UpstreamProviderUnknown
	}
	snapshot, err := loadRequestUpstreamSnapshot(ctx, svc.entFromContext(ctx), ch, price.KeyRef)
	if err != nil {
		log.Warn(ctx, "读取本次请求的上游类型失败", log.Int("channel_id", ch.ID), log.Cause(err))
	}
	if snapshot == nil {
		return objects.UpstreamProviderUnknown
	}
	return snapshot.Provider
}

func appliedUpstreamMultiplier(settings objects.ChannelUpstreamSettings, manual decimal.Decimal, snapshot *objects.UpstreamKeySnapshot, now time.Time) objects.AppliedCostMultiplier {
	applied := objects.AppliedCostMultiplier{Value: manual, Source: objects.CostMultiplierManual, Provider: objects.UpstreamProviderUnknown}
	if !settings.Enabled || settings.CostMode != objects.ChannelCostModeUpstream {
		return applied
	}
	applied.Source = objects.CostMultiplierEstimated
	if snapshot == nil {
		return applied
	}
	if snapshot.Provider.BalanceOnly() {
		applied.Source = objects.CostMultiplierManual
		return applied
	}
	applied.Provider = snapshot.Provider
	if snapshot.Rate == nil || (snapshot.RateState != objects.UpstreamQuerySuccess && snapshot.RateState != objects.UpstreamQueryError) {
		return applied
	}
	rate := snapshot.Rate
	if now.Sub(rate.SyncedAt) > 30*time.Minute || now.Sub(rate.ObservedAt) > 30*time.Minute || (rate.ValidUntil != nil && !now.Before(*rate.ValidUntil)) {
		return applied
	}
	applied.Value, applied.Source, applied.ObservedAt = rate.Multiplier, objects.CostMultiplierUpstream, &rate.ObservedAt
	if snapshot.RateState != objects.UpstreamQuerySuccess || now.Sub(rate.SyncedAt) > time.Duration(settings.RefreshIntervalMinutes)*time.Minute {
		applied.Source = objects.CostMultiplierCached
	}
	return applied
}

func (svc *ChannelService) upstreamChannel(ctx context.Context, id int, scope scopes.ScopeSlug) (*ent.Channel, error) {
	if err := authz.RequireScope(ctx, scope); err != nil {
		return nil, err
	}
	return authz.RunWithScopeDecision(ctx, scope, func(ctx context.Context) (*ent.Channel, error) { return svc.entFromContext(ctx).Channel.Get(ctx, id) })
}

func (svc *ChannelService) upstreamState(ctx context.Context, ch *ent.Channel) (*objects.ChannelUpstreamState, error) {
	rows, err := svc.entFromContext(ctx).ChannelUpstreamStatus.Query().Where(channelupstreamstatus.ChannelID(ch.ID)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load upstream snapshots: %w", err)
	}
	return upstreamStateFromSnapshots(ch, rows), nil
}

func currentUpstreamSnapshots(ch *ent.Channel, rows []*ent.ChannelUpstreamStatus) map[string]*objects.UpstreamKeySnapshot {
	byKey := make(map[string]*objects.UpstreamKeySnapshot, len(rows))
	for _, row := range rows {
		snapshot := row.Snapshot
		if snapshot == nil || snapshot.QueryVersion < upstream.QueryVersion && snapshot.Provider == objects.UpstreamProviderUnknown &&
			(snapshot.BalanceState == objects.UpstreamQueryUnsupported || snapshot.BalanceState == objects.UpstreamQueryAuthRequired) {
			continue
		}
		if row.ConfigFingerprint == upstreamConfigFingerprint(ch, row.KeyFingerprint) {
			byKey[row.KeyFingerprint] = snapshot
		}
	}
	return byKey
}

func upstreamStateFromSnapshots(ch *ent.Channel, rows []*ent.ChannelUpstreamStatus) *objects.ChannelUpstreamState {
	byKey := currentUpstreamSnapshots(ch, rows)
	state := &objects.ChannelUpstreamState{ChannelID: objects.GUID{ID: ch.ID, Type: ent.TypeChannel}, Settings: ch.Settings.UpstreamSettings(), ManualMultiplier: channelManualMultiplier(ch), Provider: objects.UpstreamProviderUnknown, Keys: []*objects.ChannelUpstreamKeyState{}, KeySessionReuse: ch.Settings == nil || !ch.Settings.DisableKeySessionReuse}
	state.EnabledCredentialCount = len(lo.Uniq(ch.Credentials.GetEnabledCredentialRefs(ch.DisabledAPIKeys)))
	if ch.Type == channel.TypeAnthropicGcp && ch.Credentials.GCP != nil && ch.Credentials.GCP.JSONData != "" {
		// This channel authenticates with the service account instead of rotating API keys.
		state.EnabledCredentialCount = 1
	}
	enabled := lo.SliceToMap(ch.Credentials.GetEnabledAPIKeys(ch.DisabledAPIKeys), func(key string) (string, bool) { return key, true })
	now := time.Now()
	for _, key := range lo.Uniq(ch.Credentials.GetAllAPIKeys()) {
		ref := upstream.KeyRef(key)
		snapshot := byKey[ref]
		if snapshot == nil {
			snapshot = upstream.EmptySnapshot()
		}
		if snapshot.Provider != objects.UpstreamProviderUnknown {
			state.Provider = snapshot.Provider
		}
		keySettings := ch.Settings.KeySettingsFor(ref)
		item := &objects.ChannelUpstreamKeyState{KeyRef: ref, Label: upstream.MaskKey(key), Remark: keySettings.Remark, Priority: keySettings.Priority, AccountRef: keySettings.AccountRef, Disabled: !enabled[key], Snapshot: snapshot, Applied: appliedUpstreamMultiplier(state.Settings, state.ManualMultiplier, snapshot, now)}
		if !state.RefreshDue && state.Settings.Enabled && !item.Disabled && ch.Status != channel.StatusArchived {
			if account := ch.UpstreamCredentials.Account(item.AccountRef); account != nil {
				state.RefreshDue = upstreamChecksDue(item.Snapshot, account, state.Settings, refreshAssignedKey, false, false, now).any()
			}
		}
		if snapshot.Rate != nil {
			item.UpstreamMultiplier = lo.ToPtr(snapshot.Rate.Multiplier)
		}
		state.Keys = append(state.Keys, item)
	}
	populateUpstreamAccounts(ch, state, now)
	return state
}

func (svc *ChannelService) ChannelUpstreamStates(ctx context.Context, ids []int) ([]*objects.ChannelUpstreamState, error) {
	if len(ids) > 100 {
		return nil, fmt.Errorf("at most 100 channels per query")
	}
	if err := authz.RequireScope(ctx, scopes.ScopeReadChannels); err != nil {
		return nil, err
	}
	ids = lo.Uniq(ids)
	states := make([]*objects.ChannelUpstreamState, 0, len(ids))
	if len(ids) == 0 {
		return states, nil
	}
	client := svc.entFromContext(ctx)
	channels, err := client.Channel.Query().Where(channel.IDIn(ids...)).
		Select(channel.FieldID, channel.FieldStatus, channel.FieldType, channel.FieldBaseURL, channel.FieldSettings,
			channel.FieldCredentials, channel.FieldDisabledAPIKeys, channel.FieldUpstreamCredentials).All(ctx)
	if err != nil {
		return nil, err
	}
	byID := lo.SliceToMap(channels, func(ch *ent.Channel) (int, *ent.Channel) { return ch.ID, ch })
	for _, id := range ids {
		if byID[id] == nil {
			return nil, fmt.Errorf("channel %d not found: %w", id, &ent.NotFoundError{})
		}
	}
	snapshots, err := client.ChannelUpstreamStatus.Query().Where(channelupstreamstatus.ChannelIDIn(ids...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load upstream snapshots: %w", err)
	}
	byChannel := lo.GroupBy(snapshots, func(row *ent.ChannelUpstreamStatus) int { return row.ChannelID })
	for _, id := range ids {
		states = append(states, upstreamStateFromSnapshots(byID[id], byChannel[id]))
	}
	return states, nil
}

func (svc *ChannelService) ChannelUpstreamRefreshTargets(ctx context.Context) ([]*objects.GUID, error) {
	if err := authz.RequireScope(ctx, scopes.ScopeWriteChannels); err != nil {
		return nil, err
	}
	channels, err := svc.entFromContext(ctx).Channel.Query().Where(channel.StatusNEQ(channel.StatusArchived)).All(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]*objects.GUID, 0, len(channels))
	for _, ch := range channels {
		if ch.Settings.UpstreamSettings().Enabled {
			ids = append(ids, &objects.GUID{ID: ch.ID, Type: ent.TypeChannel})
		}
	}
	return ids, nil
}

func (svc *ChannelService) upstreamClient(ch *ent.Channel) (*upstream.Client, error) {
	client := svc.httpClient
	if ch.Settings != nil && ch.Settings.Proxy != nil {
		client = client.WithProxy(ch.Settings.Proxy)
	}
	base, err := upstream.NewClient(client, ch.BaseURL)
	if err != nil {
		return nil, err
	}
	return base.WithNewAPIManagementURL(ch.Settings.UpstreamSettings().NewAPIManagementURL)
}

func (svc *ChannelService) SetChannelNewAPIManagementURL(ctx context.Context, id int, value string) (*objects.ChannelUpstreamState, error) {
	ch, err := svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
	if err != nil {
		return nil, err
	}
	base, err := upstream.ParseNewAPIManagementURL(value)
	if err != nil {
		return nil, err
	}
	address := ""
	if base != nil {
		address = base.String()
	}
	config := ch.Settings.UpstreamSettings()
	if address == config.NewAPIManagementURL {
		return svc.upstreamState(ctx, ch)
	}
	settings := objects.ChannelSettings{}
	if ch.Settings != nil {
		settings = *ch.Settings
	}
	config.NewAPIManagementURL = address
	config.ManagementURLRevision++
	settings.Upstream = &config
	update := svc.entFromContext(ctx).Channel.UpdateOneID(id).Where(channel.UpdatedAtEQ(ch.UpdatedAt)).SetSettings(&settings)
	if ch.UpstreamCredentials != nil {
		credentials := *ch.UpstreamCredentials
		credentials.Accounts = slices.Clone(credentials.Accounts)
		for i := range credentials.Accounts {
			if credentials.Accounts[i].Provider == objects.UpstreamProviderNewAPI {
				credentials.Accounts[i].VerifiedAt = nil
			}
		}
		update.SetUpstreamCredentials(&credentials)
	}
	stored, err := update.Save(ctx)
	if err != nil {
		return nil, err
	}
	svc.reloadChannelsAfterCommit(ctx)
	return svc.upstreamState(ctx, stored)
}

func (svc *ChannelService) VerifyChannelUpstreamAccount(ctx context.Context, id int, token *string, accountID *int, accountRef *string) (*objects.UpstreamAccountVerification, error) {
	ch, err := svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
	if err != nil {
		return nil, err
	}
	credential := objects.UpstreamAccountCredentials{}
	if accountRef != nil {
		stored := ch.UpstreamCredentials.Account(*accountRef)
		if stored == nil {
			return nil, fmt.Errorf("upstream account not found")
		}
		credential = *stored
	}
	if token != nil && strings.TrimSpace(*token) != "" {
		credential.AccountToken = strings.TrimSpace(*token)
	}
	if accountID != nil {
		credential.AccountID = *accountID
	}
	client, err := svc.upstreamClient(ch)
	if err != nil {
		return nil, err
	}
	key := ""
	if accountRef != nil {
		for _, candidate := range ch.Credentials.GetAllAPIKeys() {
			if ch.Settings.KeySettingsFor(upstream.KeyRef(candidate)).AccountRef == *accountRef {
				key = candidate
				break
			}
		}
	}
	queryCtx, cancel := upstreamQueryContext(ctx)
	defer cancel()
	result := client.VerifyAccount(queryCtx, credential.AccountToken, credential.AccountID, key)
	if result.Success && accountRef != nil && token == nil && accountID == nil && credential.VerifiedAt == nil {
		credentials := *ch.UpstreamCredentials
		credentials.Accounts = slices.Clone(credentials.Accounts)
		credentials.Account(*accountRef).VerifiedAt = lo.ToPtr(time.Now().UTC())
		if err := svc.entFromContext(ctx).Channel.UpdateOneID(id).Where(channel.UpdatedAtEQ(ch.UpdatedAt)).SetUpstreamCredentials(&credentials).Exec(ctx); err != nil {
			return nil, err
		}
		svc.reloadChannelsAfterCommit(ctx)
	}
	return result, nil
}

func (svc *ChannelService) UpdateChannelUpstream(ctx context.Context, id int, input objects.UpdateChannelUpstreamInput) (*objects.ChannelUpstreamState, error) {
	if input.RefreshIntervalMinutes < 1 || input.RefreshIntervalMinutes > 1440 {
		return nil, fmt.Errorf("refresh interval must be between 1 and 1440 minutes")
	}
	if !input.CostMode.IsValid() || input.ManualMultiplier.IsNegative() {
		return nil, fmt.Errorf("invalid cost mode or multiplier")
	}
	if !input.Enabled {
		input.CostMode = objects.ChannelCostModeManual
	}
	var result *ent.Channel
	err := svc.RunInTransaction(ctx, func(ctx context.Context) error {
		ch, err := svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
		if err != nil {
			return err
		}
		// Version prices through the existing pricing service so manual values remain historical.
		if !channelManualMultiplier(ch).Equal(input.ManualMultiplier) {
			if _, err := svc.UpdateChannelCostMultiplier(ctx, id, input.ManualMultiplier); err != nil {
				return err
			}
			ch, err = svc.upstreamChannel(ctx, id, scopes.ScopeWriteChannels)
			if err != nil {
				return err
			}
		}
		settings := objects.ChannelSettings{}
		if ch.Settings != nil {
			settings = *ch.Settings
		}
		config := settings.UpstreamSettings()
		config.Enabled = input.Enabled
		config.RefreshIntervalMinutes = input.RefreshIntervalMinutes
		config.CostMode = input.CostMode
		settings.Upstream = &config
		settings.ModelPriceMultiplier = lo.ToPtr(input.ManualMultiplier)
		mutation := svc.entFromContext(ctx).Channel.UpdateOneID(id).Where(channel.UpdatedAtEQ(ch.UpdatedAt)).SetSettings(&settings)
		result, err = mutation.Save(ctx)
		if err != nil {
			return err
		}
		svc.reloadChannelsAfterCommit(ctx)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return svc.upstreamState(ctx, result)
}
