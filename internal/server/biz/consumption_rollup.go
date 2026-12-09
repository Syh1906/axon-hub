package biz

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/consumptionrollup"
)

type consumptionRollupChange struct {
	Start    time.Time
	Revision string
	Result   *ConsumptionResult
}

// Search, ordering and pagination select rows from the same published accounting scope.
// The formula version isolates an old worker's publication during a rolling upgrade.
func consumptionRollupKey(project int, input ConsumptionFilter, zone, currency string) (string, error) {
	if _, err := consumptionEnum(string(input.Dimension), "USER", "API_KEY", "API_KEY_GROUP", "CHANNEL", "MODEL"); err != nil {
		return "", err
	}
	if _, err := consumptionEnum(string(input.Metric), "COST", "CACHE"); err != nil {
		return "", err
	}
	fields := []any{"all-time-v1", consumptionVersion(input), project, input.Dimension, input.Metric, input.OmitPerformance, zone, currency}
	if input.Dimension == ConsumptionDimensionUser && input.GroupRef != nil {
		fields = append(fields, *input.GroupRef)
	}
	key, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(key)), nil
}

func ensureConsumptionRollup(ctx context.Context, client *ent.Client, project int, input ConsumptionFilter, zone, currency string, now time.Time) (*ent.ConsumptionRollup, error) {
	key, err := consumptionRollupKey(project, input, zone, currency)
	if err != nil {
		return nil, err
	}
	query := client.ConsumptionRollup.Query().Where(consumptionrollup.KeyEQ(key))
	scope, err := query.Only(ctx)
	if err == nil {
		if now.Sub(scope.LastRequestedAt) < time.Hour {
			return scope, nil
		}
		// A recently opened scope must survive idle cleanup. If cleanup won the
		// race, register the key again instead of serving a deleted header ID.
		count, err := client.ConsumptionRollup.Update().Where(consumptionrollup.IDEQ(scope.ID), consumptionrollup.LastRequestedAtEQ(scope.LastRequestedAt)).SetLastRequestedAt(now).Save(ctx)
		if err != nil {
			return nil, err
		}
		if count > 0 {
			return scope, nil
		}
	} else if !ent.IsNotFound(err) {
		return nil, err
	}
	create := client.ConsumptionRollup.Create().SetKey(key).SetProjectID(project).SetDimension(string(input.Dimension)).SetMetric(string(input.Metric)).SetOmitPerformance(input.OmitPerformance).
		SetTimezone(zone).SetCurrency(currency).SetLastRequestedAt(now).SetNextCheck(now)
	if input.Dimension == ConsumptionDimensionUser {
		create.SetNillableGroupRef(input.GroupRef)
	}
	if err := create.OnConflictColumns(consumptionrollup.FieldKey).Ignore().Exec(ctx); err != nil {
		return nil, err
	}
	return query.Only(ctx)
}
