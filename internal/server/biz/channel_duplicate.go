package biz

import (
	"context"
	"fmt"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channelmodelprice"
	"github.com/looplj/axonhub/internal/objects"
)

// DuplicateChannel creates a new channel from input, inherits the source custom
// endpoints when the input does not specify them, and copies current model prices
// from the source channel in the same transaction.
func (svc *ChannelService) DuplicateChannel(ctx context.Context, sourceID int, input ent.CreateChannelInput) (*ent.Channel, error) {
	var duplicated *ent.Channel

	err := svc.RunInTransaction(ctx, func(ctx context.Context) error {
		db := svc.entFromContext(ctx)

		source, err := db.Channel.Get(ctx, sourceID)
		if err != nil {
			return fmt.Errorf("failed to get source channel: %w", err)
		}
		if input.Endpoints == nil {
			input.Endpoints = source.Endpoints
		}
		if isZenmuxChannelType(source.Type) && isZenmuxChannelType(input.Type) && input.Credentials.ManagementAPIKey == "" {
			input.Credentials.ManagementAPIKey = source.Credentials.ManagementAPIKey
		}
		settings := objects.ChannelSettings{}
		if input.Settings != nil {
			settings = *input.Settings
		} else if source.Settings != nil {
			settings.ResponsesTransportMode = source.Settings.ResponsesTransportMode
			settings.ResponsesHeartbeat = source.Settings.ResponsesHeartbeat
			settings.ResponsesHandshakeLegacy = source.Settings.ResponsesHandshakeLegacy
			settings.ResponsesServiceTierOverride = source.Settings.ResponsesServiceTierOverride
			settings.ResponsesTierSupport = source.Settings.ResponsesTierSupport
		}
		settings.ModelPriceMultiplier = nil
		settings.ServiceTierBilling = nil
		settings.CacheWriteBilling = nil
		if source.Settings != nil {
			settings.ResponsesTierRoutingEnabled = source.Settings.ResponsesTierRoutingEnabled
			settings.ModelPriceMultiplier = source.Settings.ModelPriceMultiplier
			settings.ServiceTierBilling = source.Settings.ServiceTierBilling
			settings.CacheWriteBilling = source.Settings.CacheWriteBilling
		}
		input.Settings = &settings

		ch, err := svc.createChannel(ctx, input)
		if err != nil {
			return err
		}

		prices, err := db.ChannelModelPrice.Query().
			Where(
				channelmodelprice.ChannelID(sourceID),
			).
			All(ctx)
		if err != nil {
			return fmt.Errorf("failed to query source channel model prices: %w", err)
		}

		now := time.Now()
		for _, price := range prices {
			if _, err := svc.createChannelModelPrice(ctx, ch.ID, price.ModelID, price.Price, now); err != nil {
				return fmt.Errorf("failed to copy channel model price: %w", err)
			}
		}

		duplicated = ch

		return nil
	})
	if err != nil {
		return nil, err
	}
	if ent.TxFromContext(ctx) == nil {
		duplicated.Unwrap()
	}

	svc.reloadChannelsAfterCommit(ctx)

	return duplicated, nil
}
