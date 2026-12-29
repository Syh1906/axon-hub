package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	stdsql "database/sql"
	"errors"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/apikeyoperation"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
)

func managementDigest(value any) string {
	data, _ := json.Marshal(value)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (s *APIKeyService) managementProjectWithUser(ctx context.Context) (int, context.Context, error) {
	ctx, _, err := s.resolveAuthoritativeUser(ctx)
	if err != nil {
		return 0, ctx, err
	}
	if err := authz.RequireScope(ctx, scopes.ScopeWriteAPIKeys); err != nil {
		return 0, ctx, xerrors.NewCodedErrorWithExtensions(
			xerrors.ErrCodeForbidden,
			err.Error(),
			map[string]any{"resource": "project_scope"},
		).WithCause(err)
	}
	return s.groupProjectWithUser(contexts.WithPrimaryRead(ctx), true)
}

func (s *APIKeyService) invalidateAPIKeyCachesByIDs(ctx context.Context, projectID int, ids []int) {
	if len(ids) == 0 {
		return
	}
	evictCtx := context.WithoutCancel(ctx)
	db := s.entFromContext(evictCtx)
	keys, err := authz.RunAsHost(evictCtx, db, "reconcile-api-key-cache-invalidation", func(hostCtx context.Context) ([]string, error) {
		rows, err := db.APIKey.Query().
			Where(apikey.ProjectIDEQ(projectID), apikey.IDIn(ids...)).
			Select(apikey.FieldKey).
			All(contexts.WithPrimaryRead(hostCtx))
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(rows))
		for _, k := range rows {
			if k.Key != "" {
				out = append(out, k.Key)
			}
		}
		return out, nil
	})
	if err != nil {
		log.Warn(ctx, "failed to load reconciled API keys for cache invalidation", log.Cause(err))
		return
	}
	s.evictAPIKeyCaches(evictCtx, keys...)
}

var allowedManagementRowMessages = map[string]struct{}{
	"fixed balance changed; reload before saving":                                   {},
	"fixed balance cannot be negative":                                              {},
	"fixed balance must be empty to disable":                                        {},
	"invalid fixed credit change":                                                   {},
	"budget schedule changes before the grant deadline":                             {},
	"existing temporary budget expires at a different time":                         {},
	"temporary budget window changed; reopen before saving":                         {},
	"invalid temporary amount":                                                      {},
	"budget amount exceeds storage range":                                           {},
	"group name already exists":                                                     {},
	"group changed; reload before saving":                                           {},
	"key changed; reload before saving":                                             {},
	"budget changed; reload before saving":                                          {},
	"budget settings changed; reload before saving":                                 {},
	"group name required":                                                           {},
	"group name must contain 1 to 128 characters":                                   {},
	"name must contain 1 to 128 characters":                                         {},
	"key name must contain 1 to 128 characters":                                     {},
	"service account scopes must be explicitly selected":                            {},
	"personal API key can only be modified by its creator or a system owner":        {},
	"system key cannot be managed here":                                             {},
	"operation row already committed with different input":                          {},
	"only project owner or admin can create user API keys":                          {},
	"permission denied: project API keys require project admin permissions":         {},
	"insufficient permissions to grant requested scopes":                            {},
	"insufficient permissions to grant the requested API key scopes":                {},
	"template does not belong to current project":                                   {},
	"template and API key must belong to the same project":                          {},
	"template has no profiles":                                                      {},
	"template has no profile":                                                       {},
	"unsupported management action":                                                 {},
	"at most 100 initial keys per row":                                              {},
	"missing key":                                                                   {},
	"missing row":                                                                   {},
	"missing budget rule":                                                           {},
	"invalid key type":                                                              {},
	"new keys inherit the group budget":                                             {},
	"user not found in context":                                                     {},
	"authenticated user is required":                                                {},
	"invalid timezone":                                                              {},
	"duplicate budget period":                                                       {},
	"invalid budget amount":                                                         {},
	"budget amount cannot be negative":                                              {},
}

func isAllowedManagementRowMessage(msg string) bool {
	if _, ok := allowedManagementRowMessages[msg]; ok {
		return true
	}
	lower := strings.ToLower(msg)
	for _, prefix := range []string{
		"duplicate name in submitted scope:",
		"duplicate key name in group:",
		"invalid ip",
		"invalid cidr",
		"api key in target group",
		"budget ",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	if strings.Contains(msg, "API Key in target group") && strings.HasSuffix(msg, "already exists") {
		return true
	}
	return false
}

// sanitizeManagementRowError uses a strict allowlist so only known business
// validation/conflict messages or structured CodedErrors reach GraphQL row results;
// all other unknown/internal errors are logged server-side and masked.
func sanitizeManagementRowError(ctx context.Context, err error) string {
	if err == nil {
		return ""
	}
	if ent.IsNotFound(err) {
		return "target resource no longer exists; reload before saving"
	}
	var coded *xerrors.CodedError
	if errors.As(err, &coded) && coded.Message != "" {
		if strings.HasPrefix(err.Error(), "cannot move group members to ungrouped:") {
			return "cannot move group members to ungrouped: " + coded.Message
		}
		return coded.Message
	}
	msg := err.Error()
	if isAllowedManagementRowMessage(msg) {
		return msg
	}
	log.Error(ctx, "sanitized internal management row error", log.Cause(err))
	return "operation failed due to an internal error"
}

// runManagementRowTx executes a single management row in its own transaction
// and distinguishes rolled-back row business errors from commit/infrastructure
// errors whose outcome is unknown to the caller.
func (s *APIKeyService) runManagementRowTx(ctx context.Context, opts *stdsql.TxOptions, fn func(context.Context) error) (rowErr error, unknownErr error) {
	if ent.TxFromContext(ctx) != nil {
		return nil, errors.New("applyKeyManagement cannot run inside an outer transaction")
	}

	db := s.entFromContext(ctx)
	var (
		tx  *ent.Tx
		err error
	)
	if opts == nil {
		tx, err = db.Tx(ctx)
	} else {
		tx, err = db.BeginTx(ctx, opts)
	}
	if err != nil {
		log.Error(ctx, "failed to start management row transaction", log.Cause(err))
		return nil, errors.New("failed to start management row transaction")
	}

	committed := false
	defer func() {
		if r := recover(); r != nil {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, stdsql.ErrTxDone) {
				log.Error(ctx, "failed to rollback management row transaction after panic", log.Cause(rbErr))
			}
			panic(r)
		}
		if !committed {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, stdsql.ErrTxDone) {
				log.Error(ctx, "failed to rollback management row transaction", log.Cause(rbErr))
				if unknownErr == nil {
					unknownErr = errors.New("management row rollback failed")
				}
			}
		}
	}()

	txCtx := ent.NewContext(ent.NewTxContext(ctx, tx), tx.Client())
	if err := fn(txCtx); err != nil {
		return err, nil
	}
	if err := tx.Commit(); err != nil {
		log.Error(ctx, "management row commit outcome uncertain", log.Cause(err))
		return nil, errors.New("management row commit outcome uncertain")
	}
	committed = true
	return nil, nil
}

// Each row is an independent transaction. A receipt commits with the objects;
// retrying a lost response never creates a second set of credentials.
func (s *APIKeyService) ApplyKeyManagement(ctx context.Context, templates *APIKeyProfileTemplateService, operationID string, rows []*KeyManagementRow) ([]*KeyManagementResult, error) {
	projectID, ctx, err := s.managementProjectWithUser(ctx)
	if err != nil {
		return nil, err
	}
	if operationID == "" || len(operationID) > 64 {
		return nil, xerrors.InvalidInputError("invalid operation ID")
	}
	if err := validateManagementRows(rows); err != nil {
		return nil, err
	}
	actor, _ := contexts.GetUser(ctx)
	results := make([]*KeyManagementResult, 0, len(rows))
	for _, row := range rows {
		result := &KeyManagementResult{RowID: row.RowID, KeyIDs: []int{}}
		// 先查回执再锁账户。调整固定额度时，滚动用量必须包含等锁期间已提交的结算。
		var opts *stdsql.TxOptions
		if row.Budget != nil && row.Budget.FixedCredit != nil && s.entFromContext(ctx).Driver().Dialect() == dialect.MySQL {
			opts = &stdsql.TxOptions{Isolation: stdsql.LevelReadCommitted}
		}
		var (
			pendingInvalidations []string
			reconciledReceipt    bool
		)
		rowErr, unknownErr := s.runManagementRowTx(ctx, opts, func(txCtx context.Context) error {
			txCtx, collector := withAPIKeyInvalidationCollector(txCtx)
			db := s.entFromContext(txCtx)
			receiptCtx := authz.WithSystemBypass(txCtx, "key-management-receipt")
			if err := s.lockProjectForAPIKeyName(txCtx, projectID); err != nil {
				return err
			}
			digest := managementDigest(row)
			receipt, err := db.APIKeyOperation.Query().Where(apikeyoperation.ProjectIDEQ(projectID), apikeyoperation.ActorIDEQ(actor.ID), apikeyoperation.OperationIDEQ(operationID), apikeyoperation.RowIDEQ(row.RowID)).Only(receiptCtx)
			if err == nil {
				if receipt.Digest != digest {
					return fmt.Errorf("operation row already committed with different input")
				}
				result.GroupID, result.KeyIDs = receipt.GroupID, receipt.KeyIds
				reconciledReceipt = true
				return nil
			}
			if !ent.IsNotFound(err) {
				return err
			}
			// 名称操作共享项目锁；额外锁定现有密钥行并复用锁读结果，避免
			// MySQL REPEATABLE READ 下二次普通读沿用锁前旧快照通过版本校验。
			var lockedKey *ent.APIKey
			if (row.Action == "updateKey" || row.Action == "archiveKey") && row.TargetID != nil {
				q := db.APIKey.Query().Where(apikey.ProjectIDEQ(projectID), apikey.IDEQ(*row.TargetID))
				if db.Driver().Dialect() != dialect.SQLite {
					q.Unique(false).Modify(func(s *sql.Selector) { s.ForUpdate() })
				}
				lockedKey, err = q.Only(txCtx)
				if err != nil {
					return err
				}
			}
			if err := s.validateManagementRowWithKey(txCtx, projectID, row, lockedKey); err != nil {
				return err
			}
			if err := s.applyManagementRow(txCtx, templates, projectID, operationID, row, result); err != nil {
				return err
			}
			if err := db.APIKeyOperation.Create().SetProjectID(projectID).SetActorID(actor.ID).SetOperationID(operationID).SetRowID(row.RowID).SetDigest(digest).SetGroupID(result.GroupID).SetKeyIds(result.KeyIDs).Exec(receiptCtx); err != nil {
				return err
			}
			pendingInvalidations = collector.list()
			if len(pendingInvalidations) > 0 {
				keys := pendingInvalidations
				runAfterCommit(txCtx, func(committedCtx context.Context) {
					s.evictAPIKeyCaches(committedCtx, keys...)
				})
			}
			return nil
		})
		if unknownErr != nil {
			// Commit outcome is ambiguous (DB may have committed without returning ack).
			// Evicting candidate keys is safe on rollback (cache miss re-reads DB) and
			// prevents stale auth status/allowlist if commit succeeded.
			if len(pendingInvalidations) > 0 {
				s.evictAPIKeyCaches(ctx, pendingInvalidations...)
			}
			return nil, unknownErr
		}
		if reconciledReceipt && len(result.KeyIDs) > 0 {
			s.invalidateAPIKeyCachesByIDs(ctx, projectID, result.KeyIDs)
		}
		result.Success = rowErr == nil
		if rowErr != nil {
			result.Error = sanitizeManagementRowError(ctx, rowErr)
			result.KeyIDs = []int{}
			result.GroupID = 0
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *APIKeyService) KeyManagementResults(ctx context.Context, operationID string) ([]*KeyManagementResult, error) {
	projectID, ctx, err := s.managementProjectWithUser(ctx)
	if err != nil {
		return nil, err
	}
	actor, _ := contexts.GetUser(ctx)
	receipts, err := s.entFromContext(ctx).APIKeyOperation.Query().Where(apikeyoperation.ProjectIDEQ(projectID), apikeyoperation.ActorIDEQ(actor.ID), apikeyoperation.OperationIDEQ(operationID)).All(authz.WithSystemBypass(contexts.WithPrimaryRead(ctx), "key-management-receipt"))
	if err != nil {
		return nil, err
	}
	results := make([]*KeyManagementResult, 0, len(receipts))
	var reconciledIDs []int
	for _, row := range receipts {
		results = append(results, &KeyManagementResult{RowID: row.RowID, Success: true, GroupID: row.GroupID, KeyIDs: row.KeyIds})
		reconciledIDs = append(reconciledIDs, row.KeyIds...)
	}
	if len(reconciledIDs) > 0 {
		s.invalidateAPIKeyCachesByIDs(ctx, projectID, reconciledIDs)
	}
	return results, nil
}

func (s *APIKeyService) applyManagementRow(ctx context.Context, templates *APIKeyProfileTemplateService, projectID int, operationID string, row *KeyManagementRow, result *KeyManagementResult) error {
	db := s.entFromContext(ctx)
	var normalizedName *string
	if row.Name != nil {
		name := strings.TrimSpace(*row.Name)
		normalizedName = &name
	}
	actor, _ := contexts.GetUser(ctx)
	operation := managementDigest([]any{projectID, actor.ID, operationID, row.RowID})
	switch row.Action {
	case "grantGroupWindow":
		result.GroupID = *row.TargetID
		return s.grantGroupWindow(ctx, projectID, result.GroupID, actor.ID, operation, row.Grant)
	case "createGroup":
		group, err := s.SaveAPIKeyGroup(ctx, nil, *row.Name)
		if err != nil {
			return err
		}
		group, err = group.Update().SetNillableNote(row.Note).SetNillableEnabled(row.Enabled).
			SetNillableShowChannelInSelfUsage(row.ShowChannelInSelfUsage).Save(ctx)
		if err != nil {
			return err
		}
		result.GroupID = group.ID
		if err := s.applyBudgetPatch(ctx, "group", group.ID, row.Budget, operation); err != nil {
			return err
		}
		for i, input := range row.Keys {
			key, err := s.createManagedKey(ctx, templates, projectID, &group.ID, input, managementDigest([]any{operation, i}))
			if err != nil {
				return err
			}
			result.KeyIDs = append(result.KeyIDs, key.ID)
		}
	case "createKey":
		groupID := row.GroupRef
		if groupID != nil && *groupID == 0 {
			groupID = nil
		}
		for i, input := range row.Keys {
			key, err := s.createManagedKey(ctx, templates, projectID, groupID, input, managementDigest([]any{operation, i}))
			if err != nil {
				return err
			}
			result.KeyIDs = append(result.KeyIDs, key.ID)
		}
		if groupID != nil {
			result.GroupID = *groupID
		}
	case "updateGroup":
		group, err := db.APIKeyGroup.Query().Where(apikeygroup.ProjectIDEQ(projectID), apikeygroup.IDEQ(*row.TargetID)).Only(ctx)
		if err != nil {
			return err
		}
		if row.Revision == nil || group.Revision != *row.Revision {
			return fmt.Errorf("group changed; reload before saving")
		}
		_, err = group.Update().SetNillableName(normalizedName).SetNillableNote(row.Note).SetNillableEnabled(row.Enabled).
			SetNillableShowChannelInSelfUsage(row.ShowChannelInSelfUsage).AddRevision(1).Save(ctx)
		if err != nil {
			return err
		}
		result.GroupID = group.ID
		return s.applyBudgetPatch(ctx, "group", group.ID, row.Budget, operation)
	case "deleteGroup":
		return s.DeleteAPIKeyGroup(ctx, *row.TargetID)
	case "updateKey", "archiveKey":
		keyID := *row.TargetID
		input := ent.UpdateAPIKeyInput{Name: normalizedName}
		if row.GroupRef != nil {
			if *row.GroupRef == 0 {
				input.ClearGroupRef = true
			} else {
				input.GroupRef = row.GroupRef
			}
		}
		if row.SetAllowedIPs {
			if len(row.AllowedIPs) == 0 {
				input.ClearAllowedIps = true
			} else {
				input.AllowedIps = row.AllowedIPs
			}
		}
		key, err := s.UpdateAPIKey(ctx, keyID, input)
		if err != nil {
			return err
		}
		if row.Enabled != nil {
			status := apikey.StatusDisabled
			if *row.Enabled {
				status = apikey.StatusEnabled
			}
			if _, err = s.UpdateAPIKeyStatus(ctx, key.ID, status); err != nil {
				return err
			}
		}
		if row.Action == "archiveKey" {
			if _, err = s.UpdateAPIKeyStatus(ctx, key.ID, apikey.StatusArchived); err != nil {
				return err
			}
		}
		if row.TemplateID != nil {
			if _, err = s.loadManagementTemplate(ctx, templates, *row.TemplateID, key.ID); err != nil {
				return err
			}
		}
		if err = s.applyBudgetPatch(ctx, "key", key.ID, row.Budget, operation); err != nil {
			return err
		}
		result.KeyIDs = []int{key.ID}
	default:
		return fmt.Errorf("unsupported management action")
	}
	return nil
}

func (s *APIKeyService) createManagedKey(ctx context.Context, templates *APIKeyProfileTemplateService, projectID int, groupID *int, input *ManagedKeyInput, operationID string) (*ent.APIKey, error) {
	typ := input.Type
	if typ == "" {
		typ = apikey.TypePersonal
	}
	key, err := s.CreateAPIKey(ctx, ent.CreateAPIKeyInput{Name: strings.TrimSpace(input.Name), Type: &typ, ProjectID: projectID, GroupRef: groupID, Scopes: input.Scopes, AllowedIps: input.AllowedIPs})
	if err != nil {
		return nil, err
	}
	s.scheduleAPIKeyCacheInvalidation(ctx, key.Key)
	if input.TemplateID != nil {
		key, err = s.loadManagementTemplate(ctx, templates, *input.TemplateID, key.ID)
		if err != nil {
			return nil, err
		}
	}
	if err := s.applyBudgetPatch(ctx, "key", key.ID, input.Budget, operationID); err != nil {
		return nil, err
	}
	return key, nil
}

func (s *APIKeyService) loadManagementTemplate(ctx context.Context, templates *APIKeyProfileTemplateService, templateID, keyID int) (*ent.APIKey, error) {
	key, err := templates.LoadTemplate(ctx, templateID, keyID)
	if err != nil {
		return nil, err
	}
	key.Profiles.ActiveProfile = key.Profiles.Profiles[len(key.Profiles.Profiles)-1].Name
	return s.UpdateAPIKeyProfiles(ctx, key.ID, *key.Profiles)
}

func (s *APIKeyService) applyBudgetPatch(ctx context.Context, kind string, ownerID int, patch *KeyBudgetPatch, operationID string) error {
	if patch == nil {
		return nil
	}
	view, err := s.Budget(ctx, kind, ownerID)
	if err != nil {
		return err
	}
	if patch.Revision != nil && view.Revision != *patch.Revision {
		return fmt.Errorf("budget changed; reload before saving")
	}
	input := BudgetSettingsInput{
		Timezone: view.Timezone, ExpiresAt: view.ExpiresAt, Revision: view.Revision, OperationID: operationID,
		fixedCredit: patch.FixedCredit, unlimited: patch.Unlimited,
	}
	if patch.Timezone != nil {
		input.Timezone = *patch.Timezone
	}
	if patch.SetExpiry {
		input.ExpiresAt = patch.ExpiresAt
	}
	for _, window := range view.Windows {
		rule := &BudgetRuleInput{Period: window.Period, Mode: window.Mode, Limit: window.Limit, Minute: window.Minute}
		if window.PendingRule != nil {
			copy := *window.PendingRule
			rule = &copy
		}
		for _, change := range patch.Rules {
			if change.Period == rule.Period {
				copy := *change
				rule = &copy
			}
		}
		input.Rules = append(input.Rules, rule)
	}
	_, err = s.SaveBudget(ctx, kind, ownerID, input)
	return err
}
