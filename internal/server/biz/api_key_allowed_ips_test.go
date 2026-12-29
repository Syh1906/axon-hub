package biz

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

// newAllowedIPsTestCase creates a service plus the user/project pair needed to
// create API keys.
func newAllowedIPsTestCase(t *testing.T) (*APIKeyService, *ent.Client, context.Context, int) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { client.Close() })

	projectService := &ProjectService{
		ProjectCache: xcache.NewFromConfig[xcache.Entry[ent.Project]](xcache.Config{Mode: xcache.ModeMemory}),
	}

	apiKeyService := NewAPIKeyService(APIKeyServiceParams{
		CacheConfig:    xcache.Config{Mode: xcache.ModeMemory},
		Ent:            client,
		ProjectService: projectService,
		KeyPrefix:      "ah",
	})
	t.Cleanup(apiKeyService.Stop)

	ctx := ent.NewContext(context.Background(), client)
	ctx = authz.WithTestBypass(ctx)

	hashedPassword, err := HashPassword("test-password")
	require.NoError(t, err)

	testUser, err := client.User.Create().
		SetEmail(fmt.Sprintf("allowed-ips-%d@example.com", time.Now().UnixNano())).
		SetPassword(hashedPassword).
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	name := fmt.Sprintf("project-%d", time.Now().UnixNano())
	testProject, err := client.Project.Create().
		SetName(name).
		SetDescription(name).
		SetStatus(project.StatusActive).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UserProject.Create().
		SetUserID(testUser.ID).
		SetProjectID(testProject.ID).
		SetIsOwner(true).
		Save(ctx)
	require.NoError(t, err)

	return apiKeyService, client, contexts.WithUser(ctx, testUser), testProject.ID
}

// TestUpdateAPIKey_EmptyAllowedIPsLeavesListUntouched pins the behaviour the UI
// has to work around: an empty list is "leave unchanged", not "clear".
func TestUpdateAPIKey_EmptyAllowedIPsLeavesListUntouched(t *testing.T) {
	service, client, ctx, projectID := newAllowedIPsTestCase(t)

	created, err := service.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
		Name:       "restricted",
		ProjectID:  projectID,
		AllowedIps: []string{"1.2.3.4"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"1.2.3.4"}, created.AllowedIps)

	updated, err := service.UpdateAPIKey(ctx, created.ID, ent.UpdateAPIKeyInput{AllowedIps: []string{}})
	require.NoError(t, err)
	require.Equal(t, []string{"1.2.3.4"}, updated.AllowedIps,
		"an empty list must not clear the allowlist")

	reloaded, err := client.APIKey.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"1.2.3.4"}, reloaded.AllowedIps)
}

// TestUpdateAPIKey_ClearAllowedIPsEmptiesList covers the flag the UI now sends
// when the IP restriction switch is turned off.
func TestUpdateAPIKey_ClearAllowedIPsEmptiesList(t *testing.T) {
	service, client, ctx, projectID := newAllowedIPsTestCase(t)

	created, err := service.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
		Name:       "restricted",
		ProjectID:  projectID,
		AllowedIps: []string{"1.2.3.4", "10.0.0.0/8"},
	})
	require.NoError(t, err)

	updated, err := service.UpdateAPIKey(ctx, created.ID, ent.UpdateAPIKeyInput{ClearAllowedIps: true})
	require.NoError(t, err)
	require.Empty(t, updated.AllowedIps)

	reloaded, err := client.APIKey.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Empty(t, reloaded.AllowedIps, "the stored allowlist must be cleared")
}

// TestUpdateAPIKey_AllowedIPsNonEmptyAndClearMutuallyExclusive ensures setting a
// non-empty allowlist never produces duplicate column assignments even if
// ClearAllowedIps is also passed, matching PostgreSQL's single-assignment rule.
func TestUpdateAPIKey_AllowedIPsNonEmptyAndClearMutuallyExclusive(t *testing.T) {
	service, client, ctx, projectID := newAllowedIPsTestCase(t)
	ctx = contexts.WithProjectID(ctx, projectID)

	created, err := service.CreateAPIKey(ctx, ent.CreateAPIKeyInput{
		Name:       "pg-safe",
		ProjectID:  projectID,
		AllowedIps: []string{"1.2.3.4"},
	})
	require.NoError(t, err)

	updated, err := service.UpdateAPIKey(ctx, created.ID, ent.UpdateAPIKeyInput{
		AllowedIps:      []string{"10.0.0.0/8", "192.168.1.1"},
		ClearAllowedIps: true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.0/8", "192.168.1.1"}, updated.AllowedIps)

	// Capture every executed SQL statement via ent Debug driver to assert that
	// PostgreSQL's single-assignment rule ("allowed_ips" appears at most once in
	// any UPDATE SET clause) holds for both direct update and management replace/clear.
	var mu sync.Mutex
	var updateSQLs []string
	debugClient := ent.NewClient(ent.Driver(dialect.DebugWithContext(client.Driver(), func(_ context.Context, args ...any) {
		line := fmt.Sprint(args...)
		if strings.Contains(strings.ToUpper(line), "UPDATE ") && strings.Contains(strings.ToLower(line), "api_keys") {
			mu.Lock()
			updateSQLs = append(updateSQLs, line)
			mu.Unlock()
		}
	})))
	debugCtx := ent.NewContext(ctx, debugClient)

	_, err = service.UpdateAPIKey(debugCtx, created.ID, ent.UpdateAPIKeyInput{
		AllowedIps:      []string{"10.1.0.0/16"},
		ClearAllowedIps: true,
	})
	require.NoError(t, err)

	// Also verify management row replacement (non-empty) followed by explicit clear.
	refreshed, err := client.APIKey.Get(ctx, created.ID)
	require.NoError(t, err)
	results, err := service.ApplyKeyManagement(debugCtx, nil, "ip-replace", []*KeyManagementRow{{
		RowID:         "r1",
		Action:        "updateKey",
		TargetID:      &refreshed.ID,
		UpdatedAt:     &refreshed.UpdatedAt,
		SetAllowedIPs: true,
		AllowedIPs:    []string{"172.16.0.0/12"},
	}})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].Success, results[0].Error)

	afterReplace, err := client.APIKey.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"172.16.0.0/12"}, afterReplace.AllowedIps)

	results, err = service.ApplyKeyManagement(debugCtx, nil, "ip-clear", []*KeyManagementRow{{
		RowID:         "r2",
		Action:        "updateKey",
		TargetID:      &afterReplace.ID,
		UpdatedAt:     &afterReplace.UpdatedAt,
		SetAllowedIPs: true,
		AllowedIPs:    []string{},
	}})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].Success, results[0].Error)

	afterClear, err := client.APIKey.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Empty(t, afterClear.AllowedIps)

	mu.Lock()
	captured := append([]string(nil), updateSQLs...)
	mu.Unlock()
	require.GreaterOrEqual(t, len(captured), 3, "expected captured UPDATE SQLs for direct replace, management replace, and management clear")
	for _, stmt := range captured {
		lower := strings.ToLower(stmt)
		setIdx := strings.Index(lower, " set ")
		whereIdx := strings.Index(lower, " where ")
		require.Greater(t, setIdx, -1, "unexpected UPDATE SQL without SET: %s", stmt)
		setClause := lower[setIdx:]
		if whereIdx > setIdx {
			setClause = lower[setIdx:whereIdx]
		}
		require.LessOrEqual(t, strings.Count(setClause, "allowed_ips"), 1, "UPDATE must never assign allowed_ips twice in one statement: %s", stmt)
	}
}
