package biz

import (
	"context"
	"slices"

	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/apikeygroup"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/user"
)

// An hour retains numeric contributions even when the referenced key no longer exists.
// Model totals include these requests. Key, group and user totals require a matching current owner.
const consumptionKeyModelFacts ConsumptionDimension = "KEY_MODEL_FACTS"

func consumptionHourlyFilter(input ConsumptionFilter) ConsumptionFilter {
	if input.Dimension != ConsumptionDimensionChannel {
		input.Dimension = consumptionKeyModelFacts
		input.GroupRef, input.Search = nil, nil
	}
	return input
}

type consumptionKeyOwner struct {
	ID        int    `json:"id"`
	Project   int    `json:"project"`
	Entity    int    `json:"entity"`
	Name      string `json:"name"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string `json:"email"`
}

func projectConsumptionKeys(ctx context.Context, client *ent.Client, projectID int, input ConsumptionFilter, rows []consumptionGroup) ([]consumptionGroup, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	owners := map[int]consumptionKeyOwner{}
	if input.Dimension != ConsumptionDimensionModel {
		ids := make([]int, 0, len(rows))
		for _, row := range rows {
			if row.EntityID != 0 {
				ids = append(ids, row.EntityID)
			}
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
		for batch := range slices.Chunk(ids, 256) {
			q := client.APIKey.Query().Where(apikey.IDIn(batch...))
			if projectID > 0 {
				q.Where(apikey.ProjectIDEQ(projectID))
			}
			var found []consumptionKeyOwner
			err := q.Modify(func(q *sql.Selector) {
				name, entity := q.C(apikey.FieldName), q.C(apikey.FieldID)
				if input.Dimension == ConsumptionDimensionAPIKeyGroup || input.GroupRef != nil {
					g := sql.Table(apikeygroup.Table)
					q.Join(g).OnP(sql.And(sql.ColumnsEQ(q.C(apikey.FieldGroupRef), g.C(apikeygroup.FieldID)), sql.ColumnsEQ(q.C(apikey.FieldProjectID), g.C(apikeygroup.FieldProjectID))))
					if input.GroupRef != nil {
						q.Where(sql.EQ(g.C(apikeygroup.FieldID), *input.GroupRef))
					}
					if input.Dimension == ConsumptionDimensionAPIKeyGroup {
						entity, name = g.C(apikeygroup.FieldID), g.C(apikeygroup.FieldName)
					}
				}
				q.Select(sql.As(q.C(apikey.FieldID), "id"), sql.As(q.C(apikey.FieldProjectID), "project"))
				if input.Dimension == ConsumptionDimensionUser {
					u := sql.Table(user.Table)
					q.Join(u).On(q.C(apikey.FieldUserID), u.C(user.FieldID)).Where(sql.EQ(u.C(user.FieldDeletedAt), 0))
					q.AppendSelect(sql.As(u.C(user.FieldID), "entity"), sql.As(u.C(user.FieldFirstName), "first_name"), sql.As(u.C(user.FieldLastName), "last_name"), sql.As(u.C(user.FieldEmail), "email"))
				} else {
					q.AppendSelect(sql.As(entity, "entity"), sql.As(name, "name"))
				}
			}).Scan(schematype.SkipSoftDelete(ctx), &found)
			if err != nil {
				return nil, err
			}
			for _, o := range found {
				owners[o.ID] = o
			}
		}
	}
	type entityModel struct {
		id    int
		model string
	}
	index := make(map[entityModel]int, len(rows))
	out := rows[:0]
	for _, row := range rows {
		if input.Dimension != ConsumptionDimensionAPIKeyGroup {
			row.ExactCost = nil
		}
		if input.Dimension == ConsumptionDimensionModel {
			row.EntityID = 0
			row.Name = row.Model
		} else {
			o, ok := owners[row.EntityID]
			if !ok || o.Project != row.SourceProjectID {
				continue
			}
			row.EntityID, row.Name = o.Entity, o.Name
			row.FirstName, row.LastName, row.Email = o.FirstName, o.LastName, o.Email
		}
		row.SourceProjectID = 0
		k := entityModel{row.EntityID, row.Model}
		if i, ok := index[k]; ok {
			out[i].add(row)
		} else {
			index[k] = len(out)
			out = append(out, row)
		}
	}
	return out, nil
}
