package biz

import (
	"time"

	"github.com/looplj/axonhub/internal/objects"
)

type ChannelModelCacheRetentionFilter struct {
	StartTime    *time.Time     `json:"startTime,omitempty"`
	EndTime      *time.Time     `json:"endTime,omitempty"`
	ProjectID    *objects.GUID  `json:"projectID,omitempty"`
	ChannelIDs   []objects.GUID `json:"channelIDs,omitempty"`
	ChannelTags  []string       `json:"channelTags,omitempty"`
	WebsiteHosts []string       `json:"websiteHosts,omitempty"`
	ModelIDs     []string       `json:"modelIDs,omitempty"`
	Limit        *int           `json:"limit,omitempty"`
	Offset       *int           `json:"offset,omitempty"`
}

type ChannelModelCacheRetentionRule struct {
	MinPromptTokens int     `json:"minPromptTokens"`
	MinIdleSeconds  int     `json:"minIdleSeconds"`
	MaxGapSeconds   int     `json:"maxGapSeconds"`
	MinHitRate      float64 `json:"minHitRate"`
	MinValidSamples int     `json:"minValidSamples"`
}

type ChannelModelCacheRetentionStat struct {
	ChannelID      objects.GUID `json:"channelID"`
	ChannelName    *string      `json:"channelName,omitempty"`
	ChannelType    *string      `json:"channelType,omitempty"`
	ChannelStatus  *string      `json:"channelStatus,omitempty"`
	ChannelDeleted bool         `json:"channelDeleted"`
	ChannelTags    []string     `json:"channelTags"`
	WebsiteHost    *string      `json:"websiteHost,omitempty"`
	ModelID        string       `json:"modelID"`

	RequestCount      int      `json:"requestCount"`
	TotalInputTokens  int64    `json:"totalInputTokens"`
	TotalCachedTokens int64    `json:"totalCachedTokens"`
	AvgCacheHitRate   *float64 `json:"avgCacheHitRate,omitempty"`

	ValidSampleCount        int `json:"validSampleCount"`
	ActiveHitCount          int `json:"activeHitCount"`
	PartialHitCount         int `json:"partialHitCount"`
	InvalidationSampleCount int `json:"invalidationSampleCount"`
	UnknownMissCount        int `json:"unknownMissCount"`

	AvgHitGapSeconds    *float64 `json:"avgHitGapSeconds,omitempty"`
	P90HitGapSeconds    *float64 `json:"p90HitGapSeconds,omitempty"`
	MaxHitGapSeconds    *float64 `json:"maxHitGapSeconds,omitempty"`
	EstimatedTtlSeconds *int     `json:"estimatedTtlSeconds,omitempty"`
	SampleSufficient    bool     `json:"sampleSufficient"`
}

type ChannelModelCacheRetentionResult struct {
	WindowStart          time.Time                         `json:"windowStart"`
	WindowEnd            time.Time                         `json:"windowEnd"`
	RawDataAvailableFrom *time.Time                        `json:"rawDataAvailableFrom,omitempty"`
	PartialRawCoverage   bool                              `json:"partialRawCoverage"`
	TotalCount           int                               `json:"totalCount"`
	HasMore              bool                              `json:"hasMore"`
	Rule                 *ChannelModelCacheRetentionRule   `json:"rule"`
	Items                []*ChannelModelCacheRetentionStat `json:"items"`
}
