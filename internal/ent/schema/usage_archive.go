package schema

import (
	"entgo.io/contrib/entgql"
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
)

// UsageArchive keeps only compact numeric statistics after detail removal. The
// original timestamp and attribution preserve time filters without retaining
// prompts, responses, headers, IP addresses or price snapshots.
type UsageArchive struct{ ent.Schema }

func (UsageArchive) Fields() []ent.Field {
	fields := []ent.Field{
		field.Enum("kind").Values("request", "usage", "execution").Immutable(),
		field.Int("source_id").Immutable(),
		field.String("restore_ref").MaxLen(64).Optional().Nillable().Immutable().Annotations(entgql.Skip()),
		field.Int("request_id").Immutable(),
		field.Int("project_id").Immutable(),
		field.String("client_session_id").MaxLen(256).Optional().Nillable().
			SchemaType(map[string]string{dialect.MySQL: "varbinary(256)"}).
			Comment("Session identifier supplied by the client"),
		field.Int("api_key_id").Default(0).Immutable(),
		field.Int("channel_id").Default(0).Immutable(),
		field.String("model_id").Immutable(),
		field.String("request_model_id").Default("").Immutable(),
		field.String("request_status").MaxLen(16).Default("").Immutable(),
		field.String("request_source").MaxLen(16).Default("api").Immutable(),
		field.Time("occurred_at").Immutable(),
		field.Int("billing_group_id").Optional().Nillable().Annotations(entgql.Skip()),
		field.JSON("billing_evidence", &objects.GroupBillingEvidence{}).Optional().Annotations(entgql.Skip()),
		field.Float("billed_cost").Optional().Nillable().Annotations(entgql.Skip()),
		field.Bool("billing_estimated").Default(false).Annotations(entgql.Skip()),
		field.Float("total_cost").Optional().Nillable(),
		field.Float("cache_creation_cost").Default(0),
		field.Float("first_token_sum").Default(0),
		field.Float("speed_sum").Default(0),
		// 归档请求级三态计价标记（与 billing_version 共同判定）：
		// true 表示完整计价；false 表示存在缺价账单或已派发/未知无账单；
		// NULL 在 billing_version >= 2 表示确证免计费（fail-open），在 billing_version = 0 表示旧归档未知（fail-closed）。
		field.Bool("pricing_complete").Optional().Nillable(),
		field.Int("speed_version").Default(0),
		field.Int("billing_version").Default(0),
	}
	for _, name := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "prompt_cached_tokens",
		"prompt_write_cached_tokens", "completion_reasoning_tokens", "cache_requests", "cache_input",
		"success_count", "outcome_count", "first_token_count", "speed_count"} {
		fields = append(fields, field.Int64(name).Default(0))
	}
	return fields
}

func (UsageArchive) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("restore_ref").Unique().StorageKey("usage_archives_by_restore_ref"),
		index.Fields("project_id", "billing_group_id", "occurred_at").StorageKey("usage_archive_by_billing_group_time"),
		index.Fields("kind", "source_id").Unique().StorageKey("usage_archive_by_source"),
		index.Fields("request_id").StorageKey("usage_archive_by_request_id"),
		index.Fields("kind", "occurred_at").StorageKey("usage_archive_by_kind_time"),
		index.Fields("project_id", "kind", "occurred_at").StorageKey("usage_archive_by_project_kind_time"),
		index.Fields("occurred_at").StorageKey("usage_archive_by_time"),
	}
}

func (UsageArchive) Annotations() []schema.Annotation {
	return []schema.Annotation{entgql.Skip(entgql.SkipAll)}
}
func (UsageArchive) Policy() ent.Policy {
	return scopes.Policy{
		Query:    scopes.QueryPolicy{scopes.OwnerRule(), scopes.UserProjectScopeReadRequestsRule(scopes.ScopeReadRequests), scopes.UserReadScopeRule(scopes.ScopeReadRequests)},
		Mutation: scopes.MutationPolicy{scopes.OwnerRule()},
	}
}
