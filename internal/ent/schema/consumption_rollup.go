package schema

import (
	"time"

	"entgo.io/contrib/entgql"
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/looplj/axonhub/internal/scopes"
)

// ConsumptionRollup publishes a complete all-time ranking for one set of accounting rules.
// An empty revision distinguishes an unfinished first backfill from a complete, empty ranking.
type ConsumptionRollup struct{ ent.Schema }

func (ConsumptionRollup) Fields() []ent.Field {
	return []ent.Field{
		field.String("key").MaxLen(64).Immutable(),
		field.Int("project_id").Immutable(),
		// Only a grouped user ranking changes the numeric contribution of an individual row.
		field.Int("group_ref").Optional().Nillable().Immutable(),
		field.String("dimension").MaxLen(24).Immutable(),
		field.String("metric").MaxLen(12).Immutable(),
		field.Bool("omit_performance").Immutable(),
		field.String("timezone").MaxLen(128).Immutable(),
		field.String("currency").MaxLen(16).Immutable(),
		field.String("revision").MaxLen(64).Default(""),
		field.Time("resolved_at").SchemaType(map[string]string{dialect.MySQL: "datetime(6)"}).Default(rollupInitialTime),
		field.Int("ready_days").Default(0),
		field.Int("total_days").Default(0),
		field.Time("next_check").SchemaType(map[string]string{dialect.MySQL: "datetime(6)"}).Default(rollupInitialTime),
		field.Time("last_requested_at").SchemaType(map[string]string{dialect.MySQL: "datetime(6)"}).Default(time.Now),
		field.Time("lease_until").SchemaType(map[string]string{dialect.MySQL: "datetime(6)"}).Default(rollupInitialTime),
		field.String("lease_token").MaxLen(36).Default(""),
	}
}

func rollupInitialTime() time.Time { return time.Unix(1, 0).UTC() }

func (ConsumptionRollup) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("key").Unique().StorageKey("consumption_rollups_by_key"),
		index.Fields("next_check", "lease_until").StorageKey("consumption_rollups_by_due"),
	}
}

func (ConsumptionRollup) Annotations() []schema.Annotation {
	return []schema.Annotation{entgql.Skip(entgql.SkipAll)}
}
func (ConsumptionRollup) Policy() ent.Policy { return consumptionRollupPolicy() }

// ConsumptionRollupDay retains exactly what was added, including days whose underlying fact rows have since expired.
type ConsumptionRollupDay struct{ ent.Schema }

func (ConsumptionRollupDay) Fields() []ent.Field {
	return []ent.Field{
		field.Int("rollup_id").Immutable(),
		field.Time("start").SchemaType(map[string]string{dialect.MySQL: "datetime(6)"}).Immutable(),
		field.String("revision").MaxLen(192),
		field.Bytes("payload").SchemaType(map[string]string{dialect.MySQL: "longblob"}),
	}
}
func (ConsumptionRollupDay) Indexes() []ent.Index {
	return []ent.Index{index.Fields("rollup_id", "start").Unique().StorageKey("consumption_rollup_days_by_start")}
}
func (ConsumptionRollupDay) Annotations() []schema.Annotation {
	return []schema.Annotation{entgql.Skip(entgql.SkipAll)}
}
func (ConsumptionRollupDay) Policy() ent.Policy { return consumptionRollupPolicy() }

// ConsumptionRollupRow keeps reconstructible arithmetic separate from the page projection.
type ConsumptionRollupRow struct{ ent.Schema }

func (ConsumptionRollupRow) Fields() []ent.Field {
	return []ent.Field{
		field.Int("rollup_id").Immutable(),
		field.String("entity_key").MaxLen(64).Immutable(),
		field.Int("entity_id").Default(0),
		field.JSON("search_terms", []string{}).Optional(),
		field.Int("group_ref").Optional().Nillable(),
		field.Bytes("summary").Optional().SchemaType(map[string]string{dialect.MySQL: "longblob"}),
		field.Text("name").Default(""),
		field.Float("sort_cost").Optional().Nillable(),
		field.Int("rank_position"),
		field.Bytes("payload").SchemaType(map[string]string{dialect.MySQL: "longblob"}),
		field.Bytes("accumulator").SchemaType(map[string]string{dialect.MySQL: "longblob"}),
	}
}
func (ConsumptionRollupRow) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("rollup_id", "entity_key").Unique().StorageKey("consumption_rollup_rows_by_entity"),
		index.Fields("rollup_id", "rank_position").StorageKey("consumption_rollup_rows_by_rank"),
	}
}
func (ConsumptionRollupRow) Annotations() []schema.Annotation {
	return []schema.Annotation{entgql.Skip(entgql.SkipAll)}
}
func (ConsumptionRollupRow) Policy() ent.Policy { return consumptionRollupPolicy() }

func consumptionRollupPolicy() ent.Policy {
	return scopes.Policy{Query: scopes.QueryPolicy{scopes.OwnerRule()}, Mutation: scopes.MutationPolicy{scopes.OwnerRule()}}
}
