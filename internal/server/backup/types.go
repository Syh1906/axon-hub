package backup

import (
	"encoding/json"
	"github.com/shopspring/decimal"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/usagelog"
	"github.com/looplj/axonhub/internal/objects"
)

type BackupData struct {
	Plugins            []*ent.Plugin              `json:"plugins,omitempty"`
	PluginStorage      []*ent.PluginStorage       `json:"plugin_storage,omitempty"`
	ChannelReferences  []*ChannelReference        `json:"channel_references,omitempty"`
	BudgetAccounts     []*BackupBudgetAccount     `json:"budget_accounts,omitempty"`
	BudgetCharges      []*ent.BudgetCharge        `json:"budget_charges,omitempty"`
	BudgetPostings     []*ent.BudgetPosting       `json:"budget_postings,omitempty"`
	BudgetChanges      []*ent.BudgetChange        `json:"budget_changes,omitempty"`
	Version            string                     `json:"version"`
	Timestamp          time.Time                  `json:"timestamp"`
	SystemConfigs      []*BackupSystemConfig      `json:"system_configs,omitempty"`
	Projects           []*BackupProject           `json:"projects,omitempty"`
	Channels           []*BackupChannel           `json:"channels"`
	Models             []*BackupModel             `json:"models"`
	ChannelModelPrices []*BackupChannelModelPrice `json:"channel_model_prices,omitempty"`
	APIKeys            []*BackupAPIKey            `json:"api_keys,omitempty"`
	APIKeyGroups       []*BackupAPIKeyGroup       `json:"api_key_groups,omitempty"`
	UsageRequests      []*BackupUsageRequest      `json:"usage_requests,omitempty"`
	UsageArchives      []*BackupUsageArchive      `json:"usage_archives,omitempty"`
	UsageLogs          []*BackupUsageLog          `json:"usage_logs,omitempty"`
}

// BackupSystemConfig is a portable system-level configuration entry. Entries
// tied to a deployment, such as its JWT secret and data storage IDs, are not
// included in backups.
type BackupSystemConfig struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type BackupProject struct {
	ent.Project
}

type BackupChannel struct {
	ent.Channel

	Credentials         objects.ChannelCredentials          `json:"credentials"`
	UpstreamCredentials *objects.ChannelUpstreamCredentials `json:"upstream_credentials,omitempty"`
}

type BackupModel struct {
	ent.Model
}

type BackupChannelRate struct {
	ChannelID   int             `json:"channel_id"`
	ChannelName string          `json:"channel_name"`
	Multiplier  decimal.Decimal `json:"multiplier"`
}

type BackupAPIKey struct {
	ChannelRates []BackupChannelRate `json:"channel_rates"`
	ent.APIKey

	ProjectName string `json:"project_name"`
	GroupName   string `json:"group_name,omitempty"`
}

type BackupAPIKeyGroup struct {
	SourceGroupID          int                 `json:"source_group_id,omitempty"`
	SourceProjectID        int                 `json:"source_project_id,omitempty"`
	GlobalRate             *decimal.Decimal    `json:"global_rate,omitempty"`
	ChannelRates           []BackupChannelRate `json:"channel_rates"`
	ProjectName            string              `json:"project_name"`
	Name                   string              `json:"name"`
	Note                   string              `json:"note"`
	Enabled                bool                `json:"enabled"`
	ShowChannelInSelfUsage bool                `json:"show_channel_in_self_usage"`
}

type BackupChannelModelPrice struct {
	ChannelID   int                `json:"channel_id,omitempty"`
	ChannelName string             `json:"channel_name"`
	ModelID     string             `json:"model_id"`
	Price       objects.ModelPrice `json:"price"`
	ReferenceID string             `json:"reference_id"`
}

type BackupUsageRequest struct {
	ent.Request

	ProjectName string `json:"project_name,omitempty"`
	ChannelName string `json:"channel_name,omitempty"`
	APIKeyKey   string `json:"api_key_key,omitempty"`
}

func (r BackupUsageRequest) MarshalJSON() ([]byte, error) {
	type requestData struct {
		RestoreRef                 *string                      `json:"restore_ref,omitempty"`
		ID                         int                          `json:"id,omitempty"`
		CreatedAt                  time.Time                    `json:"created_at,omitzero"`
		UpdatedAt                  time.Time                    `json:"updated_at,omitzero"`
		ProjectID                  int                          `json:"project_id,omitempty"`
		Source                     request.Source               `json:"source,omitempty"`
		ModelID                    string                       `json:"model_id,omitempty"`
		ReasoningEffort            string                       `json:"reasoning_effort,omitempty"`
		Format                     string                       `json:"format,omitempty"`
		RequestHeaders             objects.JSONRawMessage       `json:"request_headers,omitempty"`
		ResponseHeaders            objects.JSONRawMessage       `json:"response_headers,omitempty"`
		RequestBody                objects.JSONRawMessage       `json:"request_body,omitempty"`
		ResponseBody               objects.JSONRawMessage       `json:"response_body,omitempty"`
		ResponseChunks             []objects.JSONRawMessage     `json:"response_chunks,omitempty"`
		ChannelID                  int                          `json:"channel_id,omitempty"`
		ExternalID                 string                       `json:"external_id,omitempty"`
		Status                     request.Status               `json:"status,omitempty"`
		BillingDispatched          *bool                        `json:"billing_dispatched,omitempty"`
		Stream                     bool                         `json:"stream,omitempty"`
		ClientIP                   string                       `json:"client_ip,omitempty"`
		MetricsLatencyMs           *int64                       `json:"metrics_latency_ms,omitempty"`
		MetricsFirstTokenLatencyMs *int64                       `json:"metrics_first_token_latency_ms,omitempty"`
		StreamTiming               *objects.RequestStreamTiming `json:"stream_timing,omitempty"`
		MetricsReasoningDurationMs *int64                       `json:"metrics_reasoning_duration_ms,omitempty"`
		ContentSaved               bool                         `json:"content_saved,omitempty"`
		ContentStorageID           *int                         `json:"content_storage_id,omitempty"`
		ContentStorageKey          *string                      `json:"content_storage_key,omitempty"`
		ContentSavedAt             *time.Time                   `json:"content_saved_at,omitempty"`
		ProjectName                string                       `json:"project_name,omitempty"`
		ChannelName                string                       `json:"channel_name,omitempty"`
		APIKeyKey                  string                       `json:"api_key_key,omitempty"`
	}

	return json.Marshal(requestData{RestoreRef: r.RestoreRef,
		ID:                         r.ID,
		CreatedAt:                  r.CreatedAt,
		UpdatedAt:                  r.UpdatedAt,
		ProjectID:                  r.ProjectID,
		Source:                     r.Source,
		ModelID:                    r.ModelID,
		ReasoningEffort:            r.ReasoningEffort,
		Format:                     r.Format,
		RequestHeaders:             r.RequestHeaders,
		ResponseHeaders:            r.ResponseHeaders,
		RequestBody:                r.RequestBody,
		ResponseBody:               r.ResponseBody,
		ResponseChunks:             r.ResponseChunks,
		ChannelID:                  r.ChannelID,
		ExternalID:                 r.ExternalID,
		Status:                     r.Status,
		BillingDispatched:          r.BillingDispatched,
		Stream:                     r.Stream,
		ClientIP:                   r.ClientIP,
		MetricsLatencyMs:           r.MetricsLatencyMs,
		MetricsFirstTokenLatencyMs: r.MetricsFirstTokenLatencyMs,
		StreamTiming:               r.StreamTiming,
		MetricsReasoningDurationMs: r.MetricsReasoningDurationMs,
		ContentSaved:               r.ContentSaved,
		ContentStorageID:           r.ContentStorageID,
		ContentStorageKey:          r.ContentStorageKey,
		ContentSavedAt:             r.ContentSavedAt,
		ProjectName:                r.ProjectName,
		ChannelName:                r.ChannelName,
		APIKeyKey:                  r.APIKeyKey,
	})
}

type BackupUsageLog struct {
	BillingGroupName string `json:"billing_group_name,omitempty"`
	ent.UsageLog

	ProjectName string `json:"project_name,omitempty"`
	ChannelName string `json:"channel_name,omitempty"`
	APIKeyKey   string `json:"api_key_key,omitempty"`
}

func (l BackupUsageLog) MarshalJSON() ([]byte, error) {
	type usageLogData struct {
		RestoreRef                         *string                      `json:"restore_ref,omitempty"`
		BillingGroupName                   string                       `json:"billing_group_name,omitempty"`
		BillingGroupID                     *int                         `json:"billing_group_id,omitempty"`
		BilledCost                         *float64                     `json:"billed_cost,omitempty"`
		BilledItems                        []objects.CostItem           `json:"billed_items,omitempty"`
		BillingEstimated                   bool                         `json:"billing_estimated,omitempty"`
		ID                                 int                          `json:"id,omitempty"`
		CreatedAt                          time.Time                    `json:"created_at,omitzero"`
		UpdatedAt                          time.Time                    `json:"updated_at,omitzero"`
		RequestID                          int                          `json:"request_id,omitempty"`
		ProjectID                          int                          `json:"project_id,omitempty"`
		ChannelID                          int                          `json:"channel_id,omitempty"`
		ModelID                            string                       `json:"model_id,omitempty"`
		PromptTokens                       int64                        `json:"prompt_tokens,omitempty"`
		CompletionTokens                   int64                        `json:"completion_tokens,omitempty"`
		TotalTokens                        int64                        `json:"total_tokens,omitempty"`
		PromptAudioTokens                  int64                        `json:"prompt_audio_tokens,omitempty"`
		PromptCachedTokens                 int64                        `json:"prompt_cached_tokens,omitempty"`
		PromptCachedTokensReported         *bool                        `json:"prompt_cached_tokens_reported,omitempty"`
		PromptWriteCachedTokens            int64                        `json:"prompt_write_cached_tokens,omitempty"`
		PromptWriteCachedTokens5m          int64                        `json:"prompt_write_cached_tokens_5m,omitempty"`
		PromptWriteCachedTokens1h          int64                        `json:"prompt_write_cached_tokens_1h,omitempty"`
		CompletionAudioTokens              int64                        `json:"completion_audio_tokens,omitempty"`
		CompletionReasoningTokens          int64                        `json:"completion_reasoning_tokens,omitempty"`
		CompletionAcceptedPredictionTokens int64                        `json:"completion_accepted_prediction_tokens,omitempty"`
		CompletionRejectedPredictionTokens int64                        `json:"completion_rejected_prediction_tokens,omitempty"`
		Source                             usagelog.Source              `json:"source,omitempty"`
		Format                             string                       `json:"format,omitempty"`
		TotalCost                          *float64                     `json:"total_cost,omitempty"`
		CostItems                          []objects.CostItem           `json:"cost_items,omitempty"`
		CostPriceReferenceID               string                       `json:"cost_price_reference_id,omitempty"`
		CostSnapshot                       *objects.RequestCostSnapshot `json:"cost_snapshot,omitempty"`
		ProjectName                        string                       `json:"project_name,omitempty"`
		ChannelName                        string                       `json:"channel_name,omitempty"`
		APIKeyKey                          string                       `json:"api_key_key,omitempty"`
	}

	return json.Marshal(usageLogData{RestoreRef: l.RestoreRef, BillingGroupName: l.BillingGroupName, BillingGroupID: l.BillingGroupID, BilledCost: l.BilledCost, BilledItems: l.BilledItems, BillingEstimated: l.BillingEstimated,
		ID:                                 l.ID,
		CreatedAt:                          l.CreatedAt,
		UpdatedAt:                          l.UpdatedAt,
		RequestID:                          l.RequestID,
		ProjectID:                          l.ProjectID,
		ChannelID:                          l.ChannelID,
		ModelID:                            l.ModelID,
		PromptTokens:                       l.PromptTokens,
		CompletionTokens:                   l.CompletionTokens,
		TotalTokens:                        l.TotalTokens,
		PromptAudioTokens:                  l.PromptAudioTokens,
		PromptCachedTokens:                 l.PromptCachedTokens,
		PromptCachedTokensReported:         l.PromptCachedTokensReported,
		PromptWriteCachedTokens:            l.PromptWriteCachedTokens,
		PromptWriteCachedTokens5m:          l.PromptWriteCachedTokens5m,
		PromptWriteCachedTokens1h:          l.PromptWriteCachedTokens1h,
		CompletionAudioTokens:              l.CompletionAudioTokens,
		CompletionReasoningTokens:          l.CompletionReasoningTokens,
		CompletionAcceptedPredictionTokens: l.CompletionAcceptedPredictionTokens,
		CompletionRejectedPredictionTokens: l.CompletionRejectedPredictionTokens,
		Source:                             l.Source,
		Format:                             l.Format,
		TotalCost:                          l.TotalCost,
		CostItems:                          l.CostItems,
		CostPriceReferenceID:               l.CostPriceReferenceID,
		CostSnapshot:                       l.CostSnapshot,
		ProjectName:                        l.ProjectName,
		ChannelName:                        l.ChannelName,
		APIKeyKey:                          l.APIKeyKey,
	})
}

const (
	BackupVersion   = "1.9"
	BackupVersionV9 = "1.8"
	BackupVersionV8 = "1.7"
	BackupVersionV7 = "1.6"
	BackupVersionV6 = "1.5"
	BackupVersionV5 = "1.4"
	BackupVersionV4 = "1.3"
	BackupVersionV1 = "1.0"
	BackupVersionV2 = "1.1"
	BackupVersionV3 = "1.2"
)

type BackupOptions struct {
	IncludeSystemConfigs bool
	IncludeProjects      bool
	IncludeChannels      bool
	IncludeModels        bool
	IncludeAPIKeys       bool
	IncludeModelPrices   bool
	IncludeUsageStats    bool
	IncludeRequestLogs   bool
}

type ConflictStrategy string

const (
	ConflictStrategySkip      ConflictStrategy = "skip"
	ConflictStrategyOverwrite ConflictStrategy = "overwrite"
	ConflictStrategyError     ConflictStrategy = "error"
)

type RestoreOptions struct {
	ChannelMappings            []*ChannelRestoreMapping
	IncludeSystemConfigs       bool
	IncludeProjects            bool
	IncludeChannels            bool
	IncludeModels              bool
	IncludeAPIKeys             bool
	IncludeModelPrices         bool
	IncludeUsageStats          bool
	IncludeRequestLogs         bool
	ProjectConflictStrategy    ConflictStrategy
	ChannelConflictStrategy    ConflictStrategy
	ModelConflictStrategy      ConflictStrategy
	ModelPriceConflictStrategy ConflictStrategy
	APIKeyConflictStrategy     ConflictStrategy
}
