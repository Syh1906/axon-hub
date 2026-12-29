package gql

import (
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/looplj/axonhub/internal/pkg/xerrors"
)

func TestSkipMutationTransactionMatchesFieldsForAnyOperationName(t *testing.T) {
	schema := gqlparser.MustLoadSchema(&ast.Source{Input: `
		type Query { ok: Boolean }
		type Mutation {
			testChannel(id: ID!): Boolean
			testChannelAPIKeys(id: ID!): Boolean
			testChannelAPIKey(id: ID!, key: String!): Boolean
			bulkImportChannels: Boolean
			refreshChannelUpstreams: Boolean
			verifyChannelUpstreamAccount: Boolean
			createChannel(name: String!): Boolean
			applyKeyManagement: Boolean
			deleteAPIKeys: Boolean
			startCleanupTask: Boolean
			setCleanupTaskPaused: Boolean
			triggerGcCleanup: Boolean
		}
	`})

	cases := []struct {
		name     string
		query    string
		vars     map[string]any
		skip     bool
		conflict bool
	}{
		{"anonymous testChannel", `mutation { testChannel(id: "1") }`, nil, true, false},
		{"named testChannelAPIKeys", `mutation TestChannelAPIKeys { testChannelAPIKeys(id: "1") }`, nil, true, false},
		{"single key test", `mutation TestKey { testChannelAPIKey(id: "1", key: "k") }`, nil, true, false},
		{"bulk import", `mutation Import { bulkImportChannels }`, nil, true, false},
		{"refresh", `mutation Refresh { refreshChannelUpstreams }`, nil, true, false},
		{"verify", `mutation { verifyChannelUpstreamAccount }`, nil, true, false},
		{"ordinary mutation", `mutation { createChannel(name: "x") }`, nil, false, false},
		{"applyKeyManagement direct", `mutation { applyKeyManagement }`, nil, true, false},
		{"applyKeyManagement aliased", `mutation { m: applyKeyManagement }`, nil, true, false},
		{"applyKeyManagement inline fragment", `mutation { ... on Mutation { applyKeyManagement } }`, nil, true, false},
		{"applyKeyManagement fragment spread", `mutation { ...Manage } fragment Manage on Mutation { applyKeyManagement }`, nil, true, false},
		{"applyKeyManagement with __typename", `mutation { __typename applyKeyManagement }`, nil, true, false},
		{"deleteAPIKeys keeps outer tx", `mutation { deleteAPIKeys }`, nil, false, false},
		{"deleteAPIKeys with __typename keeps outer tx", `mutation { __typename deleteAPIKeys }`, nil, false, false},
		{"mixed skip and tx fields rejected", `mutation { applyKeyManagement deleteAPIKeys }`, nil, true, true},
		{"mixed fragment spread rejected", `mutation { deleteAPIKeys ...Manage } fragment Manage on Mutation { applyKeyManagement }`, nil, true, true},
		{"mixed skipped by variable directive allowed", `mutation($skipDelete: Boolean!) { applyKeyManagement deleteAPIKeys @skip(if: $skipDelete) }`, map[string]any{"skipDelete": true}, true, false},
		{"mixed included by variable directive rejected", `mutation($skipDelete: Boolean!) { applyKeyManagement deleteAPIKeys @skip(if: $skipDelete) }`, map[string]any{"skipDelete": false}, true, true},
		{"cleanup start", `mutation { startCleanupTask }`, nil, true, false},
		{"cleanup pause", `mutation { setCleanupTaskPaused }`, nil, true, false},
		{"legacy cleanup", `mutation { triggerGcCleanup }`, nil, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, errs := gqlparser.LoadQuery(schema, tc.query)
			require.Empty(t, errs)
			oc := &graphql.OperationContext{
				Doc:       doc,
				Operation: doc.Operations[0],
				Variables: tc.vars,
			}
			skip, conflictErr := classifyMutationTransaction(oc)
			if tc.conflict {
				require.NotNil(t, conflictErr)
				require.Equal(t, xerrors.ErrCodeInvalidInput, conflictErr.Extensions["code"])
			} else {
				require.Nil(t, conflictErr)
				require.Equal(t, tc.skip, skip)
			}
		})
	}
}
