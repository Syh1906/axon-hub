package biz

import (
	"context"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
)

func (s *APIKeyService) onLoadOneKey(ctx context.Context, cacheKey string) (*ent.APIKey, error) {
	// Read from primary so a deleted or rotated key cannot be revived from a lagging replica.
	bypassCtx := authz.WithSystemBypass(contexts.WithPrimaryRead(ctx), "apikey-cache-load-one")
	return s.loadAPIKeyByKey(bypassCtx, cacheKey)
}

func (s *APIKeyService) onLoadAPIKeysSince(ctx context.Context, since time.Time) ([]*ent.APIKey, time.Time, error) {
	bypassCtx := authz.WithSystemBypass(ctx, "apikey-cache-load-since")
	return s.loadAPIKeysSince(bypassCtx, since)
}
