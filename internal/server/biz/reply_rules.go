package biz

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/pkg/replyrule"
)

func replyRulesKey(channelID int) string {
	if channelID == 0 {
		return "reply_rules"
	}
	return "reply_rules.channel." + strconv.Itoa(channelID)
}

type cachedReplyRules struct {
	raw    string
	config replyrule.Config
}

func (s *SystemService) ReplyRules(ctx context.Context, channelID int) (replyrule.Config, error) {
	value, err := s.getSystemValue(ctx, replyRulesKey(channelID))
	if ent.IsNotFound(err) {
		mode := "inherit"
		if channelID == 0 {
			mode = "custom"
		}
		return replyrule.Config{Mode: mode, Rules: []replyrule.Rule{}}, nil
	}
	if err != nil {
		return replyrule.Config{}, err
	}
	if v, ok := s.replyRules.Load(channelID); ok {
		if cached, ok := v.(cachedReplyRules); ok && cached.raw == value {
			return cached.config, nil
		}
	}
	config, err := replyrule.Parse([]byte(value))
	if err == nil {
		s.replyRules.Store(channelID, cachedReplyRules{value, config})
	}
	return config, err
}

func (s *SystemService) SaveReplyRules(ctx context.Context, channelID int, data []byte) error {
	cfg, err := replyrule.Parse(data)
	if err != nil {
		return err
	}
	value, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = authz.RunAsHost(ctx, s.entFromContext(ctx), "save-reply-rules", func(host context.Context) (bool, error) {
		return true, s.setSystemValue(host, replyRulesKey(channelID), string(value))
	})
	if err == nil && ent.TxFromContext(ctx) != nil {
		s.invalidateSystemValueCache(ctx, replyRulesKey(channelID))
	}
	return err
}
