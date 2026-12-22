package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/samber/lo"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/pkg/xregexp"
	"github.com/looplj/axonhub/internal/pkg/xtime"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/llm/httpclient"
)

type ModelServiceParams struct {
	fx.In

	ChannelService *ChannelService
	SystemService  *SystemService
	Ent            *ent.Client
	CodexSnapshots *CodexSnapshotService
}

func NewModelService(params ModelServiceParams) *ModelService {
	return &ModelService{
		AbstractService: &AbstractService{
			db: params.Ent,
		},
		channelService: params.ChannelService,
		systemService:  params.SystemService,
		codexSnapshots: params.CodexSnapshots,
	}
}

type ModelService struct {
	*AbstractService

	channelService *ChannelService
	systemService  *SystemService
	codexSnapshots *CodexSnapshotService
}

// validateModelSettings validates regex patterns in model settings.
func (svc *ModelService) validateModelSettings(settings *objects.ModelSettings) error {
	return validateModelSettings(settings)
}

func validateModelSettings(settings *objects.ModelSettings) error {
	if settings == nil {
		return nil
	}
	if err := settings.ContextSettings.Validate(); err != nil {
		return err
	}

	if len(settings.CodexCatalog) > 0 && string(settings.CodexCatalog) != "null" {
		if _, err := decodeCodexDefinition(settings.CodexCatalog); err != nil {
			return err
		}
	}

	settings.NormalizeRoutingPolicy()
	if !objects.IsValidLoadBalancerStrategy(settings.LoadBalancerStrategy) {
		return fmt.Errorf("invalid load balancer strategy %q", settings.LoadBalancerStrategy)
	}
	if !objects.IsValidTraceStickyMode(settings.TraceStickyMode) {
		return fmt.Errorf("invalid trace sticky mode %q", settings.TraceStickyMode)
	}

	if len(settings.Associations) == 0 {
		return nil
	}

	for _, assoc := range settings.Associations {
		if assoc == nil {
			continue
		}
		if !assoc.Disabled && assoc.Type == "channel_request" && (assoc.ChannelRequest == nil || assoc.ChannelRequest.ChannelID <= 0) {
			return fmt.Errorf("channel_request association requires a channel")
		}

		if err := validateAssociationVersionOrder(assoc); err != nil {
			return err
		}

		if err := validateModelAssociationWhen(assoc.When); err != nil {
			return fmt.Errorf("invalid when condition: %w", err)
		}

		// Validate ChannelRegex pattern
		if assoc.ChannelRegex != nil && assoc.ChannelRegex.Pattern != "" {
			if err := xregexp.ValidateRegex(assoc.ChannelRegex.Pattern); err != nil {
				return fmt.Errorf("invalid regex pattern in channel_regex association: %w", err)
			}
		}

		// Validate ChannelTagsRegex pattern
		if assoc.ChannelTagsRegex != nil && assoc.ChannelTagsRegex.Pattern != "" {
			if err := xregexp.ValidateRegex(assoc.ChannelTagsRegex.Pattern); err != nil {
				return fmt.Errorf("invalid regex pattern in channel_tags_regex association: %w", err)
			}
		}

		// Validate Regex pattern
		if assoc.Regex != nil && assoc.Regex.Pattern != "" {
			if err := xregexp.ValidateRegex(assoc.Regex.Pattern); err != nil {
				return fmt.Errorf("invalid regex pattern in regex association: %w", err)
			}
		}

		// Validate Exclude patterns
		if assoc.Regex != nil && len(assoc.Regex.Exclude) > 0 {
			for _, exclude := range assoc.Regex.Exclude {
				if exclude.ChannelNamePattern != "" {
					if err := xregexp.ValidateRegex(exclude.ChannelNamePattern); err != nil {
						return fmt.Errorf("invalid regex pattern in exclude rule: %w", err)
					}
				}
			}
		}

		if assoc.ModelID != nil && len(assoc.ModelID.Exclude) > 0 {
			for _, exclude := range assoc.ModelID.Exclude {
				if exclude.ChannelNamePattern != "" {
					if err := xregexp.ValidateRegex(exclude.ChannelNamePattern); err != nil {
						return fmt.Errorf("invalid regex pattern in exclude rule: %w", err)
					}
				}
			}
		}
	}

	return nil
}

func validateModelAssociationWhen(when *objects.ModelAssociationWhen) error {
	if when == nil {
		return nil
	}

	if !when.Enabled {
		return nil
	}

	if when.Condition == nil {
		return fmt.Errorf("at least one supported when condition is required")
	}

	return validateFilterConditionNode(when.Condition, filterValidationOptions{
		AllowNestedGroups: true,
		MaxNestedLevels:   3,
	})
}

type filterValidationOptions struct {
	AllowNestedGroups bool
	MaxNestedLevels   int
}

func validateFilterConditionNode(condition *objects.Condition, opts filterValidationOptions) error {
	return validateFilterConditionNodeAtDepth(condition, opts, 1, true)
}

func validateFilterConditionNodeAtDepth(condition *objects.Condition, opts filterValidationOptions, depth int, requireGroup bool) error {
	if condition == nil {
		return nil
	}

	nodeType := condition.Type
	if nodeType == "" {
		nodeType = objects.ConditionTypeGroup
	}

	if requireGroup && nodeType != objects.ConditionTypeGroup {
		return fmt.Errorf("root when condition must be a group")
	}

	switch nodeType {
	case objects.ConditionTypeGroup:
		if len(condition.Conditions) == 0 {
			return fmt.Errorf("condition requires at least one condition or group")
		}

		if opts.MaxNestedLevels > 0 && depth > opts.MaxNestedLevels {
			return fmt.Errorf("condition nesting depth must not exceed %d", opts.MaxNestedLevels)
		}

		for _, child := range condition.Conditions {
			if child.Type == objects.ConditionTypeGroup {
				if !opts.AllowNestedGroups {
					return fmt.Errorf("nested condition groups are not allowed")
				}
			}

			if err := validateFilterConditionNodeAtDepth(&child, opts, depth+1, false); err != nil {
				return err
			}
		}

		return nil
	case "", objects.ConditionTypeCondition:
		return validateFilterLeaf(*condition)
	default:
		return fmt.Errorf("unsupported condition type %q", condition.Type)
	}
}

func validateFilterLeaf(condition objects.Condition) error {
	if condition.Field == "" {
		return fmt.Errorf("condition field is required")
	}

	if strings.HasPrefix(condition.Field, objects.ModelAssociationConditionFieldRequestHeaderPrefix) {
		return validateRequestHeaderLeaf(condition)
	}

	switch condition.Field {
	case objects.ModelAssociationConditionFieldPromptTokens:
		return validatePromptTokensLeaf(condition)
	case objects.ModelAssociationConditionFieldStream:
		return validateBoolEqualityLeaf(condition, objects.ModelAssociationConditionFieldStream)
	case objects.ModelAssociationConditionFieldRequestFormat,
		objects.ModelAssociationConditionFieldReasoningEffort:
		return validateStringEqualityLeaf(condition, condition.Field)
	case objects.ModelAssociationConditionFieldDailyTime:
		return validateDailyTimeLeaf(condition)
	case objects.ModelAssociationConditionFieldHasImage,
		objects.ModelAssociationConditionFieldHasVideo,
		objects.ModelAssociationConditionFieldHasDocument,
		objects.ModelAssociationConditionFieldHasAudio:
		return validateBoolEqualityLeaf(condition, condition.Field)
	default:
		return fmt.Errorf("unsupported condition field %q", condition.Field)
	}
}

func validatePromptTokensLeaf(condition objects.Condition) error {
	switch condition.Operator {
	case "lt", "lte", "gt", "gte", "<", "<=", ">", ">=":
	default:
		return fmt.Errorf("unsupported condition operator %q for prompt_tokens", condition.Operator)
	}

	value, ok, err := filterConditionValueToInt64(condition)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("condition value for prompt_tokens must be an integer")
	}

	if value < 0 {
		return fmt.Errorf("prompt_tokens must be greater than or equal to 0")
	}

	return nil
}

func validateBoolEqualityLeaf(condition objects.Condition, field string) error {
	switch condition.Operator {
	case "eq", "ne", "=", "==", "!=":
	default:
		return fmt.Errorf("unsupported condition operator %q for %s", condition.Operator, field)
	}

	switch condition.Value.(type) {
	case bool:
		return nil
	default:
		return fmt.Errorf("condition value for %s must be a boolean, got %T", field, condition.Value)
	}
}

func validateStringEqualityLeaf(condition objects.Condition, field string) error {
	switch condition.Operator {
	case "eq", "ne", "=", "==", "!=":
	default:
		return fmt.Errorf("unsupported condition operator %q for %s", condition.Operator, field)
	}

	value, ok := condition.Value.(string)
	if !ok || value == "" {
		return fmt.Errorf("condition value for %s must be a non-empty string", field)
	}

	return nil
}

func validateDailyTimeLeaf(condition objects.Condition) error {
	switch condition.Operator {
	case "within", "not_within":
	default:
		return fmt.Errorf("unsupported condition operator %q for daily_time", condition.Operator)
	}

	value, ok := condition.Value.(string)
	if !ok || value == "" {
		return fmt.Errorf("condition value for daily_time must be a daily time range")
	}

	if _, _, err := xtime.ParseDailyTimeRange(value); err != nil {
		return err
	}

	return nil
}

func validateRequestHeaderLeaf(condition objects.Condition) error {
	switch strings.TrimSpace(strings.ToLower(condition.Operator)) {
	case "eq", "ne", "=", "==", "!=", "<>", "contains", "not_contains", "start_with", "end_with":
	default:
		return fmt.Errorf("unsupported condition operator %q for request_header", condition.Operator)
	}

	headerName := strings.TrimSpace(strings.TrimPrefix(condition.Field, objects.ModelAssociationConditionFieldRequestHeaderPrefix))
	if headerName == "" {
		return fmt.Errorf("request header name is required")
	}
	if len(headerName) > 256 {
		return fmt.Errorf("request header name is too long")
	}
	if httpclient.IsSensitiveHeader(headerName) {
		return fmt.Errorf("request header %q is sensitive and cannot be used in conditions", headerName)
	}

	value, ok := condition.Value.(string)
	if !ok || value == "" {
		return fmt.Errorf("condition value for request_header must be a non-empty string")
	}

	return nil
}

func filterValueToInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		vv, err := v.Int64()
		return vv, err == nil
	case float64:
		return int64(v), float64(int64(v)) == v
	default:
		return 0, false
	}
}

func filterConditionValueToInt64(condition objects.Condition) (int64, bool, error) {
	value, ok := filterValueToInt64(condition.Value)
	return value, ok, nil
}

func validateModelCard(card *objects.ModelCard) error {
	if card == nil {
		return nil
	}
	if input := card.Limit.Input; input != nil && (*input <= 0 || *input > math.MaxInt32) {
		return fmt.Errorf("model card input limit must be between 1 and %d", math.MaxInt32)
	}
	if len(card.AnthropicCapabilities) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(card.AnthropicCapabilities, &fields); err != nil {
			return fmt.Errorf("model card Anthropic capabilities must be a JSON object or null: %w", err)
		}
	}
	if card.Price != nil {
		if card.Price.Multiplier != nil {
			return fmt.Errorf("standard model prices cannot include a channel multiplier")
		}
		if err := card.Price.Validate(); err != nil {
			return fmt.Errorf("invalid model price: %w", err)
		}
	}
	card.Cost = card.PriceSummary()
	return nil
}

// CreateModel creates a new model with the provided input.
func (svc *ModelService) CreateModel(ctx context.Context, input ent.CreateModelInput) (*ent.Model, error) {
	input.Developer = NormalizeModelDeveloper(input.Developer)
	if err := validateModelIdentity(modelMatchType(input.MatchType), input.ModelID, input.PublicModelIds); err != nil {
		return nil, err
	}
	input.PublicModelIds = normalizePublicModelIDs(input.PublicModelIds)
	if err := validateModelCard(input.ModelCard); err != nil {
		return nil, err
	}

	// Validate regex patterns in settings if provided
	if input.Settings != nil {
		if err := svc.validateModelSettings(input.Settings); err != nil {
			return nil, err
		}
	}

	// Check if a model with the same developer and modelId already exists
	existing, err := svc.entFromContext(ctx).Model.Query().
		Where(model.ModelID(input.ModelID), model.MatchTypeEQ(modelMatchType(input.MatchType))).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("failed to check model existence: %w", err)
	}

	if existing != nil {
		return nil, xerrors.DuplicateNameError("model", input.ModelID)
	}

	createBuilder := svc.entFromContext(ctx).Model.Create().
		SetInput(input)

	if input.Remark != nil {
		createBuilder.SetRemark(*input.Remark)
	}

	model, err := createBuilder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create model: %w", err)
	}

	return model, nil
}

// BulkCreateModels creates multiple models with the provided inputs.
func (svc *ModelService) BulkCreateModels(ctx context.Context, inputs []*ent.CreateModelInput) ([]*ent.Model, error) {
	// Check for duplicates in the input
	inputMap := make(map[string]bool)

	for _, input := range inputs {
		input.Developer = NormalizeModelDeveloper(input.Developer)
		if err := validateModelIdentity(modelMatchType(input.MatchType), input.ModelID, input.PublicModelIds); err != nil {
			return nil, err
		}
		input.PublicModelIds = normalizePublicModelIDs(input.PublicModelIds)
		if err := validateModelCard(input.ModelCard); err != nil {
			return nil, err
		}

		if input.Settings != nil {
			if err := svc.validateModelSettings(input.Settings); err != nil {
				return nil, err
			}
		}

		key := fmt.Sprintf("%s:%s", modelMatchType(input.MatchType), input.ModelID)
		if inputMap[key] {
			return nil, fmt.Errorf("duplicate model in input: developer '%s' and modelId '%s'", input.Developer, input.ModelID)
		}

		inputMap[key] = true
	}

	// Check if any models already exist
	existingModels, err := svc.entFromContext(ctx).Model.Query().
		Where(func(s *sql.Selector) {
			var predicates []*sql.Predicate
			for _, input := range inputs {
				predicates = append(predicates, sql.And(
					sql.EQ(model.FieldMatchType, modelMatchType(input.MatchType)),
					sql.EQ(model.FieldModelID, input.ModelID),
				))
			}

			s.Where(sql.Or(predicates...))
		}).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing models: %w", err)
	}

	if len(existingModels) > 0 {
		existingKeys := lo.Map(existingModels, func(m *ent.Model, _ int) string {
			return fmt.Sprintf("%s:%s", m.Developer, m.ModelID)
		})

		return nil, fmt.Errorf("models already exist: %v", existingKeys)
	}

	// Create all models in a transaction
	bulk := make([]*ent.ModelCreate, len(inputs))
	for i, input := range inputs {
		createBuilder := svc.entFromContext(ctx).Model.Create().
			SetInput(*input)

		if input.Remark != nil {
			createBuilder.SetRemark(*input.Remark)
		}

		bulk[i] = createBuilder
	}

	models, err := svc.entFromContext(ctx).Model.CreateBulk(bulk...).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to bulk create models: %w", err)
	}

	return models, nil
}

// UpdateModel updates an existing model with the provided input.
func (svc *ModelService) UpdateModel(ctx context.Context, id int, input *ent.UpdateModelInput) (*ent.Model, error) {
	if input.Developer != nil {
		input.Developer = lo.ToPtr(NormalizeModelDeveloper(*input.Developer))
	}
	identityChanged := input.ModelID != nil || input.MatchType != nil || input.PublicModelIds != nil || input.ClearPublicModelIds || input.AppendPublicModelIds != nil
	if identityChanged {
		current, err := svc.entFromContext(ctx).Model.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		kind, pattern, publicIDs := current.MatchType, current.ModelID, current.PublicModelIds
		if input.MatchType != nil {
			kind = *input.MatchType
		}
		if input.ModelID != nil {
			pattern = *input.ModelID
		}
		if input.ClearPublicModelIds {
			publicIDs = nil
		}
		if input.PublicModelIds != nil {
			publicIDs = input.PublicModelIds
		}
		if input.AppendPublicModelIds != nil {
			publicIDs = append(publicIDs, input.AppendPublicModelIds...)
		}
		if err := validateModelIdentity(kind, pattern, publicIDs); err != nil {
			return nil, err
		}
		input.PublicModelIds = normalizePublicModelIDs(publicIDs)
	}
	if err := validateModelCard(input.ModelCard); err != nil {
		return nil, err
	}

	// Validate regex patterns in settings if provided
	if input.Settings != nil {
		if err := svc.validateModelSettings(input.Settings); err != nil {
			return nil, err
		}
	}

	mut := svc.entFromContext(ctx).Model.UpdateOneID(id).
		SetNillableDeveloper(input.Developer).
		SetNillableModelID(input.ModelID).
		SetNillableMatchType(input.MatchType).
		SetNillableMatchPriority(input.MatchPriority).
		SetNillableType(input.Type).
		SetNillableName(input.Name).
		SetNillableGroup(input.Group).
		SetNillableStatus(input.Status).
		SetNillableIcon(input.Icon)

	if input.ClearPublicModelIds {
		mut.ClearPublicModelIds()
	}
	if input.PublicModelIds != nil {
		mut.SetPublicModelIds(input.PublicModelIds)
	}

	if input.ModelCard != nil {
		mut.SetModelCard(input.ModelCard)
	}

	if input.Settings != nil {
		mut.SetSettings(input.Settings)
	}

	if input.Remark != nil {
		mut.SetRemark(*input.Remark)
	}

	if input.ClearRemark {
		mut.ClearRemark()
	}

	model, err := mut.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to update model: %w", err)
	}

	return model, nil
}

// UpdateModelStatus updates the status of a model.
func (svc *ModelService) UpdateModelStatus(ctx context.Context, id int, status model.Status) (*ent.Model, error) {
	model, err := svc.entFromContext(ctx).Model.UpdateOneID(id).
		SetStatus(status).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to update model status: %w", err)
	}

	return model, nil
}

// DeleteModel deletes a model by ID.
func (svc *ModelService) DeleteModel(ctx context.Context, id int) error {
	if err := svc.entFromContext(ctx).Model.DeleteOneID(id).Exec(ctx); err != nil {
		return fmt.Errorf("failed to delete model: %w", err)
	}

	return nil
}

// BulkArchiveModels archives multiple models by their IDs.
func (svc *ModelService) BulkArchiveModels(ctx context.Context, ids []int) error {
	_, err := svc.entFromContext(ctx).Model.Update().
		Where(model.IDIn(ids...)).
		SetStatus(model.StatusArchived).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to bulk archive models: %w", err)
	}

	return nil
}

// BulkDisableModels disables multiple models by their IDs.
func (svc *ModelService) BulkDisableModels(ctx context.Context, ids []int) error {
	_, err := svc.entFromContext(ctx).Model.Update().
		Where(model.IDIn(ids...)).
		SetStatus(model.StatusDisabled).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to bulk disable models: %w", err)
	}

	return nil
}

// BulkEnableModels enables multiple models by their IDs.
func (svc *ModelService) BulkEnableModels(ctx context.Context, ids []int) error {
	_, err := svc.entFromContext(ctx).Model.Update().
		Where(model.IDIn(ids...)).
		SetStatus(model.StatusEnabled).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to bulk enable models: %w", err)
	}

	return nil
}

// BulkDeleteModels deletes multiple models by their IDs.
func (svc *ModelService) BulkDeleteModels(ctx context.Context, ids []int) error {
	_, err := svc.entFromContext(ctx).Model.Delete().
		Where(model.IDIn(ids...)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("failed to bulk delete models: %w", err)
	}

	return nil
}

// QueryModelChannelConnections queries channels and their models based on model associations.
// Results are ordered by the matching order of associations.
func (svc *ModelService) QueryModelChannelConnections(ctx context.Context, associations []*objects.ModelAssociation) ([]*ModelChannelConnection, error) {
	return svc.QueryModelChannelConnectionsForModel(ctx, associations, "")
}

func (svc *ModelService) QueryModelChannelConnectionsForModel(ctx context.Context, associations []*objects.ModelAssociation, requestModelID string) ([]*ModelChannelConnection, error) {
	return svc.PreviewModelChannelConnections(ctx, associations, requestModelID, nil)
}

func (svc *ModelService) PreviewModelChannelConnections(ctx context.Context, associations []*objects.ModelAssociation, requestModelID string, previewModelID *objects.GUID) ([]*ModelChannelConnection, error) {
	if len(associations) == 0 {
		return []*ModelChannelConnection{}, nil
	}

	for _, assoc := range associations {
		if err := validateAssociationVersionOrder(assoc); err != nil {
			return nil, err
		}
	}

	// Query all enabled/disabled channels
	channels, err := svc.entFromContext(ctx).Channel.Query().
		Where(channel.StatusIn(channel.StatusEnabled, channel.StatusDisabled)).
		Order(channel.ByOrderingWeight(sql.OrderDesc())).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query channels: %w", err)
	}

	if len(channels) == 0 {
		return []*ModelChannelConnection{}, nil
	}

	wrappedChannels := lo.Map(channels, func(ch *ent.Channel, _ int) *Channel { return &Channel{Channel: ch} })

	// Use the shared MatchAssociations function
	var connections []*ModelChannelConnection
	if previewModelID != nil {
		// Keep conditional alternatives until their pricing sources are known.
		matches := MatchAssociationsForModel(associations, wrappedChannels, requestModelID)
		for _, match := range matches {
			connections = append(connections, match.Connections...)
		}
		if err := svc.previewAssociationPrices(ctx, connections, previewModelID.ID); err != nil {
			return nil, err
		}
		connections = mergeAssociationPricePreviews(matches)
	} else {
		connections = MatchConnectionsForModel(associations, wrappedChannels, requestModelID)
	}
	return appendVersionPreviewWarnings(connections, associations, wrappedChannels), nil
}

// GetModelByModelID retrieves a model by its modelId and status.
func (svc *ModelService) GetModelByModelID(ctx context.Context, modelID string, status model.Status) (*ent.Model, error) {
	return svc.entFromContext(ctx).Model.Query().
		Where(
			model.ModelID(modelID),
			model.MatchTypeEQ(objects.ModelMatchExact),
			model.StatusEQ(status),
		).
		First(ctx)
}

// ListModels retrieves all models that have explicit Model entity configuration.
// Returns models with their status.
func (svc *ModelService) ListModels(ctx context.Context, statusIn []model.Status) ([]*ModelIdentityWithStatus, error) {
	query := svc.entFromContext(ctx).Model.Query()

	// Apply status filter if provided
	if len(statusIn) > 0 {
		query = query.Where(model.StatusIn(statusIn...))
	} else {
		// Default to enabled models only
		query = query.Where(model.StatusEQ(model.StatusEnabled))
	}

	models, err := query.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query configured models: %w", err)
	}

	// Convert to ModelIdentityWithStatus
	result := make([]*ModelIdentityWithStatus, 0, len(models))
	for _, m := range models {
		for _, publicID := range PublicModelIDs(m) {
			result = append(result, &ModelIdentityWithStatus{ID: publicID, Status: channel.Status(m.Status.String())})
		}
	}

	return result, nil
}

// ListEnabledModels returns enabled registered models and API key aliases whose
// resolved targets are enabled registered models. Profile model IDs restrict the
// public request IDs before mappings, matching request admission.
// When HideUnroutableModelsInList is true, configured models with no capable
// endpoint on the key-scoped channels are omitted from this public list.
func (svc *ModelService) ListEnabledModels(ctx context.Context) ([]ModelFacade, error) {
	ctx = authz.WithScopeDecision(ctx, scopes.ScopeReadChannels)
	key, _ := contexts.GetAPIKey(ctx)
	channels := svc.channelService.GetEnabledChannels()
	scope := svc.ModelChannelScope(ctx, key)
	if scope != nil {
		channels = lo.Filter(channels, func(ch *Channel, _ int) bool { return scope.Allows(ch.Channel) })
	}

	return svc.queryConfiguredModelFacades(ctx, key.GetActiveProfile(), channels, scope)
}

// queryConfiguredModelFacades queries enabled Model entities and returns them as
// ModelFacades filtered by public model IDs and effective channel associations.
func (svc *ModelService) queryConfiguredModelFacades(ctx context.Context, profile *objects.APIKeyProfile, channels []*Channel, scope *ModelChannelScope) ([]ModelFacade, error) {
	var allowedModelIDs []string
	if profile != nil {
		allowedModelIDs = profile.ModelIDs
	}

	enabledModels, err := svc.entFromContext(ctx).Model.Query().
		Where(model.StatusEQ(model.StatusEnabled)).Order(model.ByID()).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list configured models: %w", err)
	}

	systemSettings := svc.modelSettingsOrDefault(ctx)
	resolver := newModelResolver(enabledModels)
	requestIDs := make([]string, 0, len(enabledModels))
	for _, m := range enabledModels {
		requestIDs = append(requestIDs, PublicModelIDs(m)...)
	}
	if profile != nil && len(profile.ModelMappings) > 0 {
		for _, mapping := range profile.ModelMappings {
			// Regex patterns describe request IDs, not enumerable aliases. Dots
			// remain valid in concrete model IDs such as gpt-4.1.
			if mapping.From != "" && !strings.ContainsAny(mapping.From, "*?+[]{}()^$|\\") {
				requestIDs = append(requestIDs, mapping.From)
			}
		}
	}
	if len(allowedModelIDs) > 0 {
		// Explicit key aliases can be enumerated even when their mapping is a
		// pattern. They still must resolve to a published ID below.
		requestIDs = allowedModelIDs
	}

	result := make([]ModelFacade, 0, len(requestIDs))
	seen := make(map[string]bool, len(requestIDs))
	for _, requestID := range requestIDs {
		if seen[requestID] {
			continue
		}
		seen[requestID] = true
		targetID := profile.MapModel(requestID)
		for matched := range resolver.matching(targetID) {
			associations := EffectiveModelAssociationsForRequest(systemSettings, matched, targetID)
			connections := MatchConnectionsForModel(associations, channels, targetID)
			if scope != nil && len(connections) == 0 {
				excluded, err := scope.ExcludesAllTargets(associations)
				if err != nil {
					return nil, err
				}
				if excluded {
					continue
				}
			}
			if len(connections) != 0 && lo.Contains(PublicModelIDs(matched), targetID) &&
				(!systemSettings.HideUnroutableModelsInList || hasCapableEndpointForModel(ctx, matched, targetID, connections)) {
				result = append(result, ModelFacade{
					ID: requestID, TargetID: targetID, DisplayName: requestID, CreatedAt: matched.CreatedAt, Connections: connections,
					associations: associations, discoveryChannels: channels,
					Created: matched.CreatedAt.Unix(), OwnedBy: "configured", ConfiguredModel: matched,
				})
			}
			break
		}
	}

	return result, nil
}

// CountAssociatedChannels counts the number of unique channels associated with the given model associations.
func (svc *ModelService) CountAssociatedChannels(ctx context.Context, associations []*objects.ModelAssociation) (int, error) {
	return svc.countAssociatedChannels(ctx, associations)
}

// CountModelAssociatedChannels counts associated channels after applying developer-level inherited associations.
func (svc *ModelService) CountModelAssociatedChannels(ctx context.Context, m *ent.Model) (int, error) {
	settings := svc.modelSettingsOrDefault(ctx)
	if m.MatchType == "" || m.MatchType == objects.ModelMatchExact {
		return svc.countAssociatedChannels(ctx, EffectiveModelAssociations(settings, m))
	}
	channels, err := svc.queryAssociationChannels(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to query channels: %w", err)
	}
	return countMatchingChannels(modelCatalogAssociations(settings, m, channels), channels), nil
}

func (svc *ModelService) QueryUnassociatedChannels(ctx context.Context) ([]*UnassociatedChannel, error) {
	channels, err := svc.entFromContext(ctx).Channel.Query().
		Where(channel.StatusIn(channel.StatusEnabled, channel.StatusDisabled)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query channels: %w", err)
	}

	if len(channels) == 0 {
		return []*UnassociatedChannel{}, nil
	}

	models, err := svc.entFromContext(ctx).Model.Query().
		Where(model.StatusIn(model.StatusEnabled, model.StatusDisabled)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query models: %w", err)
	}

	allAssociations := make([]*objects.ModelAssociation, 0)
	systemSettings := svc.modelSettingsOrDefault(ctx)

	for _, m := range models {
		allAssociations = append(allAssociations, modelCatalogAssociations(systemSettings, m, channels)...)
	}

	return findUnassociatedChannels(channels, allAssociations), nil
}

func (svc *ModelService) countAssociatedChannels(ctx context.Context, associations []*objects.ModelAssociation) (int, error) {
	if len(associations) == 0 {
		return 0, nil
	}

	// Query all enabled/disabled channels
	channels, err := svc.queryAssociationChannels(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to query channels: %w", err)
	}

	if len(channels) == 0 {
		return 0, nil
	}

	return countMatchingChannels(associations, channels), nil
}

func countMatchingChannels(associations []*objects.ModelAssociation, channels []*ent.Channel) int {
	connections := MatchConnections(associations, lo.Map(channels, func(ch *ent.Channel, _ int) *Channel {
		return &Channel{Channel: ch}
	}))

	connections = lo.UniqBy(connections, func(conn *ModelChannelConnection) int {
		return conn.Channel.ID
	})

	return len(connections)
}

func (svc *ModelService) modelSettingsOrDefault(ctx context.Context) *SystemModelSettings {
	if svc.systemService == nil {
		return lo.ToPtr(defaultModelSettings)
	}

	return svc.systemService.ModelSettingsOrDefault(ctx)
}

func findUnassociatedChannels(channels []*ent.Channel, associations []*objects.ModelAssociation) []*UnassociatedChannel {
	if len(channels) == 0 {
		return []*UnassociatedChannel{}
	}

	// Wrap channels
	channelWrappers := make([]*Channel, 0, len(channels))
	for _, ch := range channels {
		channelWrappers = append(channelWrappers, &Channel{Channel: ch})
	}

	// Use MatchAssociations to get all associated models
	connections := MatchConnections(associations, channelWrappers)

	// Build a map of associated (channelID, modelID) combinations
	associatedMap := make(map[ChannelModelKey]bool)

	for _, conn := range connections {
		for _, entry := range conn.Models {
			key := ChannelModelKey{
				ChannelID: conn.Channel.ID,
				ModelID:   entry.RequestModel,
			}
			associatedMap[key] = true
		}
	}

	// Check each channel for unassociated models
	result := make([]*UnassociatedChannel, 0)

	for _, ch := range channels {
		channelWrapper := &Channel{Channel: ch}
		entries := channelWrapper.GetModelEntries()

		unassociatedModels := make([]string, 0)

		for modelID := range entries {
			key := ChannelModelKey{
				ChannelID: ch.ID,
				ModelID:   modelID,
			}
			if !associatedMap[key] {
				unassociatedModels = append(unassociatedModels, modelID)
			}
		}

		if len(unassociatedModels) > 0 {
			result = append(result, &UnassociatedChannel{
				Channel: ch,
				Models:  unassociatedModels,
			})
		}
	}

	return result
}

type ModelIdentify struct {
	ID string `json:"id"`
}

type UnassociatedChannel struct {
	Channel *ent.Channel `json:"channel"`
	Models  []string     `json:"models"`
}

type ModelFacade struct {
	associations      []*objects.ModelAssociation
	discoveryChannels []*Channel                // Enabled channels already restricted to the calling project and key.
	Connections       []*ModelChannelConnection `json:"-"`
	ID                string                    `json:"id"`
	TargetID          string                    `json:"-"`
	// Display name, for user-friendly display from anthropic API.
	DisplayName string `json:"display_name"`
	// Created time in seconds.
	Created int64 `json:"created"`
	// Created time in time.Time.
	CreatedAt time.Time `json:"created_at"`
	// Owned by
	OwnedBy string `json:"owned_by"`
	// ConfiguredModel is the admitted target, including for API key aliases.
	ConfiguredModel *ent.Model `json:"-"`
}
