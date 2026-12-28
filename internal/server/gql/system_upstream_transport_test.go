package gql

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"entgo.io/contrib/entgql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/hook"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestResponsesWebSocketSettingsAccessAndPersistence(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:wssettings?mode=memory&_fk=1")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	r := &Resolver{client: db, systemService: biz.NewSystemService(biz.SystemServiceParams{Ent: db})}
	member := func(scope string) context.Context {
		ctx := authz.NewUserContext(ent.NewContext(t.Context(), db), 101)
		return contexts.WithUser(ctx, &ent.User{ID: 101, Scopes: []string{scope}})
	}
	reader, writer := member("read_settings"), member("write_settings")
	settings := biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false), IdleMinutes: new(0)}
	_, err := r.Query().ResponsesWebSocketSettings(writer)
	require.Error(t, err)
	_, err = r.Mutation().UpdateResponsesWebSocketSettings(reader, settings)
	require.Error(t, err)
	ok, err := r.Mutation().UpdateResponsesWebSocketSettings(writer, settings)
	require.NoError(t, err)
	require.True(t, ok)
	saved, err := r.Query().ResponsesWebSocketSettings(reader)
	require.NoError(t, err)
	require.Equal(t, biz.ResponsesWebSocketSettings{CacheEnabled: false, IdleMinutes: 0, CacheMiB: 512, PingSeconds: 30}, *saved)
}

func TestResponsesWebSocketSettingsSystemScope(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:wssystemscope?mode=memory&_fk=1")
	defer db.Close()
	r := &Resolver{client: db, systemService: biz.NewSystemService(biz.SystemServiceParams{Ent: db})}
	withProject := func(user *ent.User) context.Context {
		ctx := authz.NewUserContext(ent.NewContext(t.Context(), db), user.ID)
		return contexts.WithProjectID(contexts.WithUser(ctx, user), 7)
	}
	grants := []string{"read_settings", "write_settings"}
	projectOwner := withProject(&ent.User{ID: 1, Edges: ent.UserEdges{ProjectUsers: []*ent.UserProject{{ProjectID: 7, IsOwner: true}}}})
	projectRole := withProject(&ent.User{ID: 2, Edges: ent.UserEdges{
		ProjectUsers: []*ent.UserProject{{ProjectID: 7}},
		Roles:        []*ent.Role{{ProjectID: new(7), Scopes: grants}},
	}})
	patch := biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(false)}
	for _, ctx := range []context.Context{projectOwner, projectRole} {
		_, err := r.Query().ResponsesWebSocketSettings(ctx)
		require.ErrorContains(t, err, "read_settings")
		_, err = r.Mutation().UpdateResponsesWebSocketSettings(ctx, patch)
		require.ErrorContains(t, err, "write_settings")
	}

	role := withProject(&ent.User{ID: 3, Edges: ent.UserEdges{Roles: []*ent.Role{{Scopes: grants}}}})
	initial, err := r.Query().ResponsesWebSocketSettings(role)
	require.NoError(t, err)
	require.True(t, initial.CacheEnabled)
	ok, err := r.Mutation().UpdateResponsesWebSocketSettings(role, patch)
	require.NoError(t, err)
	require.True(t, ok)
	owner := withProject(&ent.User{ID: 4, IsOwner: true})
	delegated, err := authz.DelegatePlugin(owner, 1, []string{"read_settings"})
	require.NoError(t, err)
	for _, ctx := range []context.Context{owner, delegated, authz.NewSystemContext(ent.NewContext(t.Context(), db))} {
		saved, err := r.Query().ResponsesWebSocketSettings(ctx)
		require.NoError(t, err)
		require.False(t, saved.CacheEnabled)
	}
	_, err = r.Mutation().UpdateResponsesWebSocketSettings(delegated, biz.UpdateResponsesWebSocketSettingsInput{CacheEnabled: new(true)})
	require.ErrorContains(t, err, "write_settings")
}

func TestResponsesWebSocketSettingsGraphQLStalePages(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:wssettingspages?mode=memory&_fk=1")
	defer db.Close()
	r := &Resolver{client: db, systemService: biz.NewSystemService(biz.SystemServiceParams{Ent: db})}
	server := handler.NewDefaultServer(NewExecutableSchema(Config{Resolvers: r}))
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	first, err := r.Query().ResponsesWebSocketSettings(ctx)
	require.NoError(t, err)
	second, err := r.Query().ResponsesWebSocketSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, first, second)

	for _, input := range []string{`{"cacheEnabled":false}`, `{"pingSeconds":60}`, `{"idleMinutes":0,"cacheEnabled":null}`} {
		body := `{"query":"mutation($input: UpdateResponsesWebSocketSettingsInput!){updateResponsesWebSocketSettings(input:$input)}","variables":{"input":` + input + `}}`
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/graphql", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		require.JSONEq(t, `{"data":{"updateResponsesWebSocketSettings":true}}`, res.Body.String())
	}
	saved, err := r.Query().ResponsesWebSocketSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, biz.ResponsesWebSocketSettings{CacheEnabled: false, IdleMinutes: 0, CacheMiB: 512, PingSeconds: 60}, *saved)
}

func TestResponsesWebSocketSettingsConcurrentGraphQLTransactions(t *testing.T) {
	for _, name := range []string{"create", "update"} {
		t.Run(name, func(t *testing.T) {
			dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "settings.db")) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
			db := enttest.NewEntClient(t, "sqlite3", dsn)
			defer db.Close()
			peer, err := ent.Open("sqlite3", dsn)
			require.NoError(t, err)
			defer peer.Close()
			ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			service := biz.NewSystemService(biz.SystemServiceParams{Ent: db})
			want := biz.DefaultResponsesWebSocketSettings()
			if name == "update" {
				require.NoError(t, service.UpdateResponsesWebSocketSettings(ctx, biz.UpdateResponsesWebSocketSettingsInput{CacheMiB: new(256)}))
				want.CacheMiB = 256
			}

			patch := func(client *ent.Client, settings *biz.SystemService, input string) {
				r := &Resolver{client: client, systemService: settings}
				server := handler.NewDefaultServer(NewExecutableSchema(Config{Resolvers: r}))
				server.Use(transactioner{entgql.Transactioner{TxOpener: client, SkipTxFunc: skipMutationTransaction}})
				writer := authz.NewUserContext(ent.NewContext(t.Context(), client), 101)
				writer = contexts.WithUser(writer, &ent.User{ID: 101, Scopes: []string{"write_settings"}})
				body := `{"query":"mutation{updateResponsesWebSocketSettings(input:` + input + `)}"}`
				req := httptest.NewRequestWithContext(writer, http.MethodPost, "/admin/graphql", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				server.ServeHTTP(res, req)
				require.JSONEq(t, `{"data":{"updateResponsesWebSocketSettings":true}}`, res.Body.String())
			}

			// Commit the peer after the outer transaction opens but before its first write.
			// Reading before claiming the row would now leave SQLite with a stale snapshot.
			interleaved := false
			db.System.Use(func(next ent.Mutator) ent.Mutator {
				return hook.SystemFunc(func(ctx context.Context, m *ent.SystemMutation) (ent.Value, error) {
					if !interleaved {
						interleaved = true
						require.NotNil(t, ent.TxFromContext(ctx))
						patch(peer, biz.NewSystemService(biz.SystemServiceParams{Ent: peer}), "{cacheEnabled:false}")
					}
					return next.Mutate(ctx, m)
				})
			})
			revision := service.ResponsesWebSocketRevision()
			patch(db, service, "{pingSeconds:60}")
			require.Greater(t, service.ResponsesWebSocketRevision(), revision)
			got, err := service.ResponsesWebSocketSettings(ctx)
			require.NoError(t, err)
			want.CacheEnabled = false
			want.PingSeconds = 60
			require.Equal(t, want, got)
		})
	}
}

func TestUpstreamTransportSettingsAccessAndPersistence(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:transportsettings?mode=memory&_fk=1")
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	r := &Resolver{client: db, systemService: biz.NewSystemService(biz.SystemServiceParams{Ent: db})}
	member := func(scopes ...string) context.Context {
		ctx := authz.NewUserContext(ent.NewContext(t.Context(), db), 101)
		return contexts.WithUser(ctx, &ent.User{ID: 101, Scopes: scopes})
	}
	reader, writer := member("read_settings"), member("write_settings")
	initial, err := r.Query().UpstreamTransportSettings(reader)
	require.NoError(t, err)
	require.Equal(t, biz.DefaultUpstreamTransportSettings(), *initial)
	_, err = r.Mutation().SetUpstreamHTTPProtocol(reader, httpclient.ProtocolHTTP1)
	require.Error(t, err)
	_, err = r.Mutation().SetUpstreamAutomaticCompression(reader, false)
	require.Error(t, err)
	_, err = r.Query().UpstreamTransportSettings(member())
	require.Error(t, err)
	_, err = r.Mutation().SetUpstreamAutomaticCompression(writer, false)
	require.NoError(t, err)
	_, err = r.Mutation().SetUpstreamHTTPProtocol(writer, httpclient.ProtocolPreferHTTP2)
	require.NoError(t, err)
	_, err = r.Mutation().SetUpstreamHTTPProtocol(writer, "invalid")
	require.Error(t, err)
	saved, err := r.Query().UpstreamTransportSettings(reader)
	require.NoError(t, err)
	require.Equal(t, biz.UpstreamTransportSettings{Protocol: httpclient.ProtocolPreferHTTP2}, *saved)
}
