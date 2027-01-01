package objects

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

type ChannelCostMode string

const (
	ChannelCostModeManual   ChannelCostMode = "MANUAL"
	ChannelCostModeUpstream ChannelCostMode = "UPSTREAM"
)

func (m ChannelCostMode) IsValid() bool {
	return m == ChannelCostModeManual || m == ChannelCostModeUpstream
}

func (m ChannelCostMode) MarshalGQL(w io.Writer) {
	_, _ = io.WriteString(w, strconv.Quote(string(m)))
}

func (m *ChannelCostMode) UnmarshalGQL(value any) error {
	s, ok := value.(string)
	if !ok || !ChannelCostMode(s).IsValid() {
		return fmt.Errorf("invalid channel cost mode")
	}
	*m = ChannelCostMode(s)
	return nil
}

type ChannelUpstreamSettings struct {
	ManagementURLRevision  int             `json:"managementURLRevision,omitempty"`
	NewAPIManagementURL    string          `json:"newAPIManagementURL,omitempty"`
	Enabled                bool            `json:"enabled"`
	RefreshIntervalMinutes int             `json:"refreshIntervalMinutes"`
	CostMode               ChannelCostMode `json:"costMode"`
}

func (s *ChannelSettings) UpstreamSettings() ChannelUpstreamSettings {
	settings := ChannelUpstreamSettings{RefreshIntervalMinutes: 10, CostMode: ChannelCostModeManual}
	if s != nil && s.Upstream != nil {
		settings = *s.Upstream
		if settings.RefreshIntervalMinutes == 0 {
			settings.RefreshIntervalMinutes = 10
		}
		if settings.CostMode == "" || !settings.Enabled {
			settings.CostMode = ChannelCostModeManual
		}
	}
	return settings
}

// ChannelUpstreamCredentials 只存入渠道敏感字段；普通查询使用不含令牌的账号状态。
type ChannelUpstreamCredentials struct {
	Accounts []UpstreamAccountCredentials `json:"accounts,omitempty"`
	// 已发布单账号数据的读取字段，仅由升级和旧备份导入使用。
	AccountToken string `json:"accountToken,omitempty"`
	AccountID    int    `json:"accountId,omitempty"`
}

type UpstreamProvider string

const (
	UpstreamProviderUnknown  UpstreamProvider = "UNKNOWN"
	UpstreamProviderNewAPI   UpstreamProvider = "NEW_API"
	UpstreamProviderSub2API  UpstreamProvider = "SUB2_API"
	UpstreamProviderDeepSeek UpstreamProvider = "DEEPSEEK"
	UpstreamProviderMoonshot UpstreamProvider = "MOONSHOT"
	UpstreamProviderBilling  UpstreamProvider = "OPENAI_BILLING"
)

func (p UpstreamProvider) BalanceOnly() bool {
	return p == UpstreamProviderDeepSeek || p == UpstreamProviderMoonshot || p == UpstreamProviderBilling
}

func (p UpstreamProvider) UsesKeyAuthentication() bool {
	return p == UpstreamProviderSub2API || p.BalanceOnly()
}

func (p UpstreamProvider) MarshalGQL(w io.Writer) {
	_, _ = io.WriteString(w, strconv.Quote(string(p)))
}

type UpstreamQueryState string

const (
	UpstreamQueryNever        UpstreamQueryState = "NEVER"
	UpstreamQuerySuccess      UpstreamQueryState = "SUCCESS"
	UpstreamQueryError        UpstreamQueryState = "ERROR"
	UpstreamQueryUnsupported  UpstreamQueryState = "UNSUPPORTED"
	UpstreamQueryAuthRequired UpstreamQueryState = "AUTH_REQUIRED"
	UpstreamQueryUnmatched    UpstreamQueryState = "UNMATCHED"
)

func (s UpstreamQueryState) MarshalGQL(w io.Writer) {
	_, _ = io.WriteString(w, strconv.Quote(string(s)))
}

type UpstreamBalanceKind string

const (
	UpstreamBalanceAccount      UpstreamBalanceKind = "ACCOUNT"
	UpstreamBalanceKey          UpstreamBalanceKind = "KEY"
	UpstreamBalanceSubscription UpstreamBalanceKind = "SUBSCRIPTION"
	UpstreamBalanceQuota        UpstreamBalanceKind = "QUOTA"
)

func (k UpstreamBalanceKind) MarshalGQL(w io.Writer) {
	_, _ = io.WriteString(w, strconv.Quote(string(k)))
}

type UpstreamBalance struct {
	UsageStart *time.Time          `json:"usageStart,omitempty"`
	UsageEnd   *time.Time          `json:"usageEnd,omitempty"`
	Kind       UpstreamBalanceKind `json:"kind"`
	Amount     *decimal.Decimal    `json:"amount,omitempty"`
	Used       *decimal.Decimal    `json:"used,omitempty"`
	Limit      *decimal.Decimal    `json:"limit,omitempty"`
	Unlimited  bool                `json:"unlimited"`
	Currency   string              `json:"currency"`
	Unit       string              `json:"unit"`
	AccountRef string              `json:"accountRef,omitempty"`
	ExpiresAt  *time.Time          `json:"expiresAt,omitempty"`
}

type UpstreamAccountSnapshot struct {
	AccountID int             `json:"accountId"`
	Balance   UpstreamBalance `json:"balance"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

type UpstreamRateSnapshot struct {
	Multiplier decimal.Decimal `json:"multiplier"`
	Group      string          `json:"group,omitempty"`
	ObservedAt time.Time       `json:"observedAt"`
	SyncedAt   time.Time       `json:"syncedAt"`
	// 跨越上游明确返回的时段边界后重新查询，不推测未返回的分组规则。
	ValidUntil *time.Time `json:"validUntil,omitempty"`
}

type UpstreamKeySnapshot struct {
	// Account queries authenticate the configured account, independently of Key ownership.
	AccountCheckedAt   *time.Time               `json:"accountCheckedAt,omitempty"`
	AccountErrorCode   string                   `json:"accountErrorCode,omitempty"`
	QueryVersion       int                      `json:"queryVersion,omitempty"`
	Provider           UpstreamProvider         `json:"provider"`
	BalanceState       UpstreamQueryState       `json:"balanceState"`
	RateState          UpstreamQueryState       `json:"rateState"`
	Balances           []UpstreamBalance        `json:"balances"`
	Account            *UpstreamAccountSnapshot `json:"account,omitempty"`
	Rate               *UpstreamRateSnapshot    `json:"rate,omitempty"`
	BalanceUpdatedAt   *time.Time               `json:"balanceUpdatedAt,omitempty"`
	BalanceCheckedAt   *time.Time               `json:"balanceCheckedAt,omitempty"`
	RateCheckedAt      *time.Time               `json:"rateCheckedAt,omitempty"`
	NextBalanceCheckAt *time.Time               `json:"nextBalanceCheckAt,omitempty"`
	NextRateCheckAt    *time.Time               `json:"nextRateCheckAt,omitempty"`
	BalanceErrorCode   string                   `json:"balanceErrorCode,omitempty"`
	RateErrorCode      string                   `json:"rateErrorCode,omitempty"`
	UpstreamTokenID    int                      `json:"upstreamTokenId,omitempty"`
	UpstreamAccountID  int                      `json:"upstreamAccountId,omitempty"`
}

type CostMultiplierSource string

const (
	CostMultiplierManual    CostMultiplierSource = "MANUAL"
	CostMultiplierUpstream  CostMultiplierSource = "UPSTREAM"
	CostMultiplierCached    CostMultiplierSource = "CACHED"
	CostMultiplierEstimated CostMultiplierSource = "ESTIMATED"
)

func (s CostMultiplierSource) MarshalGQL(w io.Writer) {
	_, _ = io.WriteString(w, strconv.Quote(string(s)))
}

type AppliedCostMultiplier struct {
	Value      decimal.Decimal      `json:"value"`
	Source     CostMultiplierSource `json:"source"`
	Provider   UpstreamProvider     `json:"provider"`
	ObservedAt *time.Time           `json:"observedAt,omitempty"`
}

// RequestCostSnapshot 保留请求时的计价依据：渠道价格引用不可变版本，模型默认价直接保存副本。
type RequestCostSnapshot struct {
	Billing *ExecutionBilling `json:"billing,omitempty"`
	// Catalog rule supplying the actual model standard price, frozen at dispatch.
	StandardPriceModelID string                `json:"standardPriceModelId,omitempty"`
	CacheWriteBilling    CacheWriteBilling     `json:"cacheWriteBilling,omitempty"`
	ServiceTier          *ServiceTierEvidence  `json:"serviceTier,omitempty"`
	Images               []ImageOutput         `json:"images,omitempty"`
	PriceReferenceID     string                `json:"priceReferenceId"`
	PricedAt             time.Time             `json:"pricedAt"`
	KeyRef               string                `json:"keyRef,omitempty"`
	KeyLabel             string                `json:"keyLabel,omitempty"`
	Applied              AppliedCostMultiplier `json:"applied"`
	ManualMultiplier     decimal.Decimal       `json:"manualMultiplier"`
	Price                *ModelPrice           `json:"-"`
	ModelPrice           *ModelPrice           `json:"modelPrice,omitempty"`
	ModelOutputLimit     int64                 `json:"modelOutputLimit,omitempty"`
}

// CurrentPrice 返回本次执行已加载的价格，或持久化的模型默认价格。
func (s *RequestCostSnapshot) CurrentPrice() *ModelPrice {
	if s == nil {
		return nil
	}
	if s.Price != nil {
		return s.Price
	}
	return s.ModelPrice
}

// DisplayMultiplier 返回实际费用项目共同使用的倍率；混合倍率不能反推统一原价。
func (s *RequestCostSnapshot) DisplayMultiplier(items []CostItem) *decimal.Decimal {
	var multiplier *decimal.Decimal
	for _, item := range items {
		if item.Multiplier == nil || (item.Quantity == 0 && item.Subtotal.IsZero()) {
			continue
		}
		if multiplier == nil {
			multiplier = item.Multiplier
		} else if !multiplier.Equal(*item.Multiplier) {
			return nil
		}
	}
	if multiplier == nil {
		return &s.Applied.Value
	}
	return multiplier
}

type ChannelUpstreamKeyState struct {
	Priority           int                   `json:"priority"`
	KeyRef             string                `json:"keyRef"`
	Label              string                `json:"label"`
	Remark             string                `json:"remark"`
	AccountRef         string                `json:"accountRef"`
	Disabled           bool                  `json:"disabled"`
	Snapshot           *UpstreamKeySnapshot  `json:"snapshot"`
	UpstreamMultiplier *decimal.Decimal      `json:"upstreamMultiplier,omitempty"`
	Applied            AppliedCostMultiplier `json:"applied"`
}

type ChannelUpstreamState struct {
	RefreshDue             bool                           `json:"refreshDue"`
	EnabledCredentialCount int                            `json:"enabledCredentialCount"`
	ChannelID              GUID                           `json:"channelId"`
	Settings               ChannelUpstreamSettings        `json:"settings"`
	ManualMultiplier       decimal.Decimal                `json:"manualMultiplier"`
	Provider               UpstreamProvider               `json:"provider"`
	Accounts               []*ChannelUpstreamAccountState `json:"accounts"`
	BalanceSummary         ChannelBalanceSummary          `json:"balanceSummary"`
	KeySessionReuse        bool                           `json:"keySessionReuse"`
	Keys                   []*ChannelUpstreamKeyState     `json:"keys"`
}

type UpdateChannelUpstreamInput struct {
	Enabled                bool            `json:"enabled"`
	RefreshIntervalMinutes int             `json:"refreshIntervalMinutes"`
	CostMode               ChannelCostMode `json:"costMode"`
	ManualMultiplier       decimal.Decimal `json:"manualMultiplier"`
}

type UpstreamAccountVerification struct {
	Success           bool   `json:"success"`
	AccountID         *int   `json:"accountId,omitempty"`
	RequiresAccountID bool   `json:"requiresAccountId"`
	ErrorCode         string `json:"errorCode"`
}

type RefreshChannelUpstreamsResult struct {
	RemainingKeyRefs []string                `json:"remainingKeyRefs"`
	FailedKeyRefs    []string                `json:"failedKeyRefs"`
	Superseded       bool                    `json:"superseded"`
	Channels         []*ChannelUpstreamState `json:"channels"`
	Refreshed        int                     `json:"refreshed"`
	Skipped          int                     `json:"skipped"`
	Failed           int                     `json:"failed"`
}
