package biz

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/consumptionrolluprow"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/objects"
)

type rollupEntityIdentity struct {
	name      string
	search    []string
	group     *int
	channel   *ent.Channel
	duplicate bool
}

// Freeze filters and labels in the same transaction as the revision. Later pages and exports
// must not mix an old ranking with a key's new group or a user's new email.
func refreshConsumptionRollupIdentity(ctx context.Context, client *ent.Client, scope *ent.ConsumptionRollup) error {
	dim := ConsumptionDimension(scope.Dimension)
	if dim == ConsumptionDimensionModel {
		return nil
	}
	var channels map[int]rollupEntityIdentity
	if dim == ConsumptionDimensionChannel {
		identity, err := loadConsumptionChannelIdentity(ctx, client, dim)
		if err != nil {
			return err
		}
		channels = make(map[int]rollupEntityIdentity, len(identity.channels))
		for _, ch := range identity.channels {
			channels[ch.ID] = rollupEntityIdentity{name: ch.Name, channel: ch, duplicate: identity.counts[ch.Name] > 1}
		}
	}
	const batchSize = 256
	for cursor := 0; ; {
		rows, err := client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID), consumptionrolluprow.RankPositionGTE(0), consumptionrolluprow.IDGT(cursor)).Order(ent.Asc(consumptionrolluprow.FieldID)).Limit(batchSize).
			Select(consumptionrolluprow.FieldID, consumptionrolluprow.FieldEntityID, consumptionrolluprow.FieldSummary, consumptionrolluprow.FieldSearchTerms, consumptionrolluprow.FieldGroupRef).All(ctx)
		if err != nil || len(rows) == 0 {
			return err
		}
		identities := channels
		if dim != ConsumptionDimensionChannel {
			ids := make([]int, len(rows))
			for i, row := range rows {
				ids[i] = row.EntityID
			}
			identities, err = readRollupEntityIdentities(ctx, client, scope, ids)
			if err != nil {
				return err
			}
		}
		changed := make(map[int]*ConsumptionEntry)
		for _, row := range rows {
			identity, ok := identities[row.EntityID]
			if !ok {
				// The raw-name filter uses current ownership. A retired identity
				// cannot match its former private search terms in a new revision.
				if (dim == ConsumptionDimensionAPIKey || dim == ConsumptionDimensionUser) && (len(row.SearchTerms) != 0 || row.GroupRef != nil) {
					if err := client.ConsumptionRollupRow.UpdateOneID(row.ID).ClearSearchTerms().ClearGroupRef().Exec(ctx); err != nil {
						return err
					}
				}
				continue
			}
			var summary ConsumptionEntry
			if err := json.Unmarshal(row.Summary, &summary); err != nil {
				return err
			}
			update := client.ConsumptionRollupRow.UpdateOneID(row.ID)
			labelChanged := identity.apply(&summary)
			searchChanged := !slices.Equal(row.SearchTerms, identity.search)
			groupChanged := (row.GroupRef == nil) != (identity.group == nil) || row.GroupRef != nil && identity.group != nil && *row.GroupRef != *identity.group
			if !labelChanged && !groupChanged && !searchChanged {
				continue
			}
			if labelChanged {
				payload, err := json.Marshal(&summary)
				if err != nil {
					return err
				}
				update.SetName(summary.Name).SetSummary(payload)
				changed[row.ID] = &summary
			}
			if searchChanged {
				update.SetSearchTerms(identity.search)
			}
			if groupChanged {
				if identity.group != nil {
					update.SetGroupRef(*identity.group)
				} else {
					update.ClearGroupRef()
				}
			}
			if err := update.Exec(ctx); err != nil {
				return err
			}
		}
		if len(changed) > 0 {
			ids := make([]int, 0, len(changed))
			for id := range changed {
				ids = append(ids, id)
			}
			full, err := client.ConsumptionRollupRow.Query().Where(consumptionrolluprow.RollupIDEQ(scope.ID), consumptionrolluprow.IDIn(ids...)).Select(consumptionrolluprow.FieldID, consumptionrolluprow.FieldPayload).All(ctx)
			if err != nil {
				return err
			}
			for _, row := range full {
				var old ConsumptionEntry
				if err := json.Unmarshal(row.Payload, &old); err != nil {
					return err
				}
				entry := changed[row.ID]
				entry.Models = old.Models
				payload, err := json.Marshal(entry)
				if err != nil {
					return err
				}
				if err := client.ConsumptionRollupRow.UpdateOneID(row.ID).SetPayload(payload).Exec(ctx); err != nil {
					return err
				}
			}
		}
		if len(rows) < batchSize {
			return nil
		}
		cursor = rows[len(rows)-1].ID
	}
}

func readRollupEntityIdentities(ctx context.Context, client *ent.Client, scope *ent.ConsumptionRollup, ids []int) (map[int]rollupEntityIdentity, error) {
	values := make(map[int]rollupEntityIdentity, len(ids))
	switch ConsumptionDimension(scope.Dimension) {
	case ConsumptionDimensionAPIKey:
		q := client.APIKey.Query().Where(apikey.IDIn(ids...))
		if scope.ProjectID != 0 {
			q.Where(apikey.ProjectIDEQ(scope.ProjectID))
		}
		keys, err := q.Select(apikey.FieldID, apikey.FieldName, apikey.FieldUserID, apikey.FieldProjectID, apikey.FieldGroupRef).All(schematype.SkipSoftDelete(ctx))
		if err != nil {
			return nil, err
		}
		labels, err := APIKeyLabels(ctx, client, keys)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			values[key.ID] = rollupEntityIdentity{name: labels[key.ID], search: []string{key.Name}, group: key.GroupRef}
		}
	case ConsumptionDimensionUser:
		owners, err := client.User.Query().Where(user.IDIn(ids...)).Select(user.FieldID, user.FieldFirstName, user.FieldLastName, user.FieldEmail).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, owner := range owners {
			full := strings.TrimSpace(owner.FirstName + " " + owner.LastName)
			name := full
			if name == "" {
				name = owner.Email
			}
			values[owner.ID] = rollupEntityIdentity{name: name, search: []string{owner.FirstName, owner.LastName, owner.Email, full}}
		}
	case ConsumptionDimensionAPIKeyGroup:
		q := client.APIKeyGroup.Query().Where(apikeygroup.IDIn(ids...))
		if scope.ProjectID != 0 {
			q.Where(apikeygroup.ProjectIDEQ(scope.ProjectID))
		} else {
			q.WithProject(func(q *ent.ProjectQuery) { q.Select(project.FieldName) })
		}
		groups, err := q.All(ctx)
		if err != nil {
			return nil, err
		}
		for _, group := range groups {
			name := group.Name
			if group.Edges.Project != nil {
				name += " · " + group.Edges.Project.Name
			}
			values[group.ID] = rollupEntityIdentity{name: name}
		}
	}
	return values, nil
}

func (i rollupEntityIdentity) apply(entry *ConsumptionEntry) bool {
	changed := entry.Name != i.name
	entry.Name = i.name
	if ch := i.channel; ch != nil {
		remark := ""
		if ch.Remark != nil {
			remark = *ch.Remark
		}
		provider := objects.ChannelProvider(string(ch.Type))
		changed = changed || entry.ChannelRemark != remark || entry.ChannelProvider != provider || entry.DuplicateName != i.duplicate || !slices.Equal(entry.ChannelTags, ch.Tags)
		entry.ChannelRemark = remark
		entry.ChannelProvider = provider
		entry.DuplicateName = i.duplicate
		entry.ChannelTags = ch.Tags
	}
	return changed
}
