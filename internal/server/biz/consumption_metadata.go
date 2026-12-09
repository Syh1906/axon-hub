package biz

import (
	"context"
	"slices"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/statisticsrevision"
)

// A missing map, or a version written by an older application instance, invalidates every dimension.
func dimensionMetadataVersion(row *ent.StatisticsRevision, dim ConsumptionDimension) string {
	if row.MetadataVersions["source"] == row.Version {
		if version, ok := row.MetadataVersions[string(dim)]; ok {
			return version
		}
	}
	return row.Version
}

func metadataAffectsDimension(m consumptionMutation, dimension ConsumptionDimension) bool {
	switch m.Type() {
	case "APIKey":
		removed := m.Op().Is(ent.OpDelete | ent.OpDeleteOne)
		groupChanged := removed || slices.Contains(m.Fields(), "group_ref") || slices.Contains(m.ClearedFields(), "group_ref") || slices.Contains(m.Fields(), "deleted_at")
		ownerChanged := removed || slices.Contains(m.Fields(), "user_id")
		return dimension == ConsumptionDimensionAPIKey || dimension == ConsumptionDimensionAPIKeyGroup && groupChanged || dimension == ConsumptionDimensionUser && (ownerChanged || groupChanged)
	case "User":
		return dimension == ConsumptionDimensionUser || dimension == ConsumptionDimensionAPIKey
	case "APIKeyGroup":
		return dimension == ConsumptionDimensionAPIKeyGroup || dimension == ConsumptionDimensionAPIKey
	case "Project":
		return dimension == ConsumptionDimensionAPIKeyGroup
	case "Channel":
		return dimension == ConsumptionDimensionChannel
	default:
		return true
	}
}

// Only identity edits take this lock. Ledger writes continue to advance their existing project/hour row.
func writeConsumptionMetadata(ctx context.Context, client *ent.Client, dates []consumptionDate, m consumptionMutation) error {
	slices.SortFunc(dates, func(a, b consumptionDate) int { return a.ProjectID - b.ProjectID })
	epoch := time.Unix(0, 0).UTC()
	for _, date := range dates {
		q := client.StatisticsRevision.Query().Where(statisticsrevision.ProjectIDEQ(date.ProjectID), statisticsrevision.OccurredAtEQ(epoch))
		if err := client.StatisticsRevision.Create().SetProjectID(date.ProjectID).SetOccurredAt(epoch).SetVersion("").OnConflictColumns(statisticsrevision.FieldProjectID, statisticsrevision.FieldOccurredAt).Ignore().Exec(ctx); err != nil {
			return err
		}
		if client.Driver().Dialect() != dialect.SQLite {
			q.Modify(func(s *sql.Selector) { s.ForUpdate() })
		}
		previous, err := q.Only(ctx)
		if err != nil {
			return err
		}
		version := uuid.NewString()
		next := map[string]string{"source": version}
		for _, dim := range []ConsumptionDimension{ConsumptionDimensionAPIKeyGroup, ConsumptionDimensionAPIKey, ConsumptionDimensionUser, ConsumptionDimensionChannel, ConsumptionDimensionModel, consumptionKeyModelFacts} {
			v := dimensionMetadataVersion(previous, dim)
			if metadataAffectsDimension(m, dim) {
				v = version
			}
			next[string(dim)] = v
		}
		if err := previous.Update().SetVersion(version).SetMetadataVersions(next).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}
