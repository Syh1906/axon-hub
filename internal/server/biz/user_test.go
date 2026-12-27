package biz

import (
	"context"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/role"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/ent/userproject"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

func setupTestUserService(t *testing.T) (*UserService, *ent.Client) {
	t.Helper()
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=1")

	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	userService := &UserService{
		UserCache:           xcache.NewFromConfig[ent.User](cacheConfig),
		permissionValidator: NewPermissionValidator(),
	}

	return userService, client
}

func setupTestUserAPIKeyService(t *testing.T, userService *UserService, client *ent.Client) *APIKeyService {
	t.Helper()

	cacheConfig := xcache.Config{Mode: xcache.ModeMemory}
	projectService := NewProjectService(ProjectServiceParams{
		CacheConfig: cacheConfig,
		Ent:         client,
	})
	apiKeyService := NewAPIKeyService(APIKeyServiceParams{
		CacheConfig:    cacheConfig,
		Ent:            client,
		ProjectService: projectService,
		KeyPrefix:      "ah",
	})
	t.Cleanup(apiKeyService.Stop)
	userService.apiKeyService = apiKeyService

	return apiKeyService
}

// createOwnerUser creates an owner user for testing permission-protected operations.
func createOwnerUser(t *testing.T, ctx context.Context, client *ent.Client) *ent.User {
	t.Helper()

	owner, err := client.User.Create().
		SetEmail("owner@test.com").
		SetPassword("password").
		SetFirstName("Owner").
		SetLastName("User").
		SetIsOwner(true).
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	return owner
}

func TestConvertUserToUserInfo_BasicUser(t *testing.T) {
	_, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a basic user without roles or projects
	testUser, err := client.User.Create().
		SetEmail("test@example.com").
		SetPassword("hashed-password").
		SetFirstName("John").
		SetLastName("Doe").
		SetPreferLanguage("en").
		SetAvatar("https://example.com/avatar.jpg").
		SetIsOwner(false).
		SetScopes([]string{"read_channels", "write_channels"}).
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Load user with edges
	testUser, err = client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		WithProjectUsers().
		Only(ctx)
	require.NoError(t, err)

	// Convert to UserInfo
	userInfo := ConvertUserToUserInfo(ctx, testUser)
	require.NotNil(t, userInfo)

	// Verify basic fields
	require.Equal(t, "test@example.com", userInfo.Email)
	require.Equal(t, "John", userInfo.FirstName)
	require.Equal(t, "Doe", userInfo.LastName)
	require.Equal(t, "en", userInfo.PreferLanguage)
	require.Equal(t, false, userInfo.IsOwner)
	require.NotNil(t, userInfo.Avatar)
	require.Equal(t, "https://example.com/avatar.jpg", *userInfo.Avatar)

	// Verify scopes
	require.ElementsMatch(t, []string{"read_channels", "write_channels"}, userInfo.Scopes)

	// Verify empty roles and projects
	require.Empty(t, userInfo.Roles)
	require.Empty(t, userInfo.Projects)
}

func TestConvertUserToUserInfo_WithGlobalRoles(t *testing.T) {
	_, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create global roles
	adminRole, err := client.Role.Create().
		SetName("Administrator").
		SetLevel(role.LevelSystem).
		SetScopes([]string{"manage_users", "manage_projects", "manage_channels"}).
		Save(ctx)
	require.NoError(t, err)

	viewerRole, err := client.Role.Create().
		SetName("Viewer").
		SetLevel(role.LevelSystem).
		SetScopes([]string{"read_channels"}).
		Save(ctx)
	require.NoError(t, err)

	// Create user with global roles
	testUser, err := client.User.Create().
		SetEmail("admin@example.com").
		SetPassword("hashed-password").
		SetFirstName("Admin").
		SetLastName("User").
		SetPreferLanguage("en").
		SetIsOwner(false).
		SetScopes([]string{"custom_scope"}).
		SetStatus(user.StatusActivated).
		AddRoles(adminRole, viewerRole).
		Save(ctx)
	require.NoError(t, err)

	// Load user with edges
	testUser, err = client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		WithProjectUsers().
		Only(ctx)
	require.NoError(t, err)

	// Convert to UserInfo
	userInfo := ConvertUserToUserInfo(ctx, testUser)
	require.NotNil(t, userInfo)

	// Verify roles
	require.Len(t, userInfo.Roles, 2)
	roleNames := []string{userInfo.Roles[0].Name, userInfo.Roles[1].Name}
	require.ElementsMatch(t, []string{"Administrator", "Viewer"}, roleNames)

	// Verify scopes include user scopes + role scopes
	expectedScopes := []string{"custom_scope", "manage_users", "manage_projects", "manage_channels", "read_channels"}
	require.ElementsMatch(t, expectedScopes, userInfo.Scopes)
}

func TestConvertUserToUserInfo_WithProjectRoles(t *testing.T) {
	_, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project-specific roles
	projectAdminRole, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"manage_project_channels", "manage_project_users"}).
		Save(ctx)
	require.NoError(t, err)

	projectMemberRole, err := client.Role.Create().
		SetName("Project Member").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"read_project_channels"}).
		Save(ctx)
	require.NoError(t, err)

	// Create user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Project").
		SetLastName("User").
		SetPreferLanguage("en").
		SetIsOwner(false).
		SetScopes([]string{}).
		SetStatus(user.StatusActivated).
		AddRoles(projectAdminRole, projectMemberRole).
		Save(ctx)
	require.NoError(t, err)

	// Create UserProject relationship
	userProject, err := client.UserProject.Create().
		SetUserID(testUser.ID).
		SetProjectID(testProject.ID).
		SetIsOwner(false).
		SetScopes([]string{"project_scope_1", "project_scope_2"}).
		Save(ctx)
	require.NoError(t, err)
	require.NotNil(t, userProject)

	// Load user with edges
	testUser, err = client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		WithProjectUsers().
		Only(ctx)
	require.NoError(t, err)

	// Convert to UserInfo
	userInfo := ConvertUserToUserInfo(ctx, testUser)
	require.NotNil(t, userInfo)

	// Verify global roles (should be empty since all roles are project-specific)
	require.Empty(t, userInfo.Roles)

	// Verify global scopes (should be empty since user has no global scopes or roles)
	require.Empty(t, userInfo.Scopes)

	// Verify projects
	require.Len(t, userInfo.Projects, 1)
	projectInfo := userInfo.Projects[0]
	require.Equal(t, testProject.ID, projectInfo.ProjectID.ID)
	require.Equal(t, ent.TypeProject, projectInfo.ProjectID.Type)
	require.Equal(t, false, projectInfo.IsOwner)
	require.ElementsMatch(t, []string{"project_scope_1", "project_scope_2"}, projectInfo.Scopes)

	// Verify project roles
	require.Len(t, projectInfo.Roles, 2)
	projectRoleNames := []string{projectInfo.Roles[0].Name, projectInfo.Roles[1].Name}
	require.ElementsMatch(t, []string{"Project Admin", "Project Member"}, projectRoleNames)
}

func TestConvertUserToUserInfo_MixedRoles(t *testing.T) {
	_, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create global role
	globalRole, err := client.Role.Create().
		SetName("Global Admin").
		SetLevel(role.LevelSystem).
		SetScopes([]string{"global_scope_1", "global_scope_2"}).
		Save(ctx)
	require.NoError(t, err)

	// Create project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project role
	projectRole, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"project_scope_1"}).
		Save(ctx)
	require.NoError(t, err)

	// Create user with both global and project roles
	testUser, err := client.User.Create().
		SetEmail("mixed@example.com").
		SetPassword("hashed-password").
		SetFirstName("Mixed").
		SetLastName("User").
		SetPreferLanguage("en").
		SetIsOwner(true).
		SetScopes([]string{"user_scope_1"}).
		SetStatus(user.StatusActivated).
		AddRoles(globalRole, projectRole).
		Save(ctx)
	require.NoError(t, err)

	// Create UserProject relationship
	_, err = client.UserProject.Create().
		SetUserID(testUser.ID).
		SetProjectID(testProject.ID).
		SetIsOwner(true).
		SetScopes([]string{"up_scope_1"}).
		Save(ctx)
	require.NoError(t, err)

	// Load user with edges
	testUser, err = client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		WithProjectUsers().
		Only(ctx)
	require.NoError(t, err)

	// Convert to UserInfo
	userInfo := ConvertUserToUserInfo(ctx, testUser)
	require.NotNil(t, userInfo)

	// Verify global roles (only global_admin)
	require.Len(t, userInfo.Roles, 1)
	require.Equal(t, "Global Admin", userInfo.Roles[0].Name)

	// Verify global scopes (user scopes + global role scopes)
	expectedGlobalScopes := []string{"user_scope_1", "global_scope_1", "global_scope_2"}
	require.ElementsMatch(t, expectedGlobalScopes, userInfo.Scopes)

	// Verify projects
	require.Len(t, userInfo.Projects, 1)
	projectInfo := userInfo.Projects[0]
	require.Equal(t, true, projectInfo.IsOwner)
	require.ElementsMatch(t, []string{"up_scope_1"}, projectInfo.Scopes)

	// Verify project roles
	require.Len(t, projectInfo.Roles, 1)
	require.Equal(t, "Project Admin", projectInfo.Roles[0].Name)
}

func TestConvertUserToUserInfo_NilUser(t *testing.T) {
	// Test with nil user
	require.Panics(t, func() {
		ConvertUserToUserInfo(context.Background(), nil)
	})
}

func TestConvertUserToUserInfo_MultipleProjects(t *testing.T) {
	_, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create multiple projects
	project1, err := client.Project.Create().
		SetName("Project 1").
		SetDescription("First project").
		Save(ctx)
	require.NoError(t, err)

	project2, err := client.Project.Create().
		SetName("Project 2").
		SetDescription("Second project").
		Save(ctx)
	require.NoError(t, err)

	// Create user
	testUser, err := client.User.Create().
		SetEmail("multi@example.com").
		SetPassword("hashed-password").
		SetFirstName("Multi").
		SetLastName("Project").
		SetPreferLanguage("en").
		SetIsOwner(false).
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create UserProject relationships
	_, err = client.UserProject.Create().
		SetUserID(testUser.ID).
		SetProjectID(project1.ID).
		SetIsOwner(true).
		SetScopes([]string{"p1_scope"}).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.UserProject.Create().
		SetUserID(testUser.ID).
		SetProjectID(project2.ID).
		SetIsOwner(false).
		SetScopes([]string{"p2_scope"}).
		Save(ctx)
	require.NoError(t, err)

	// Load user with edges
	testUser, err = client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		WithProjectUsers().
		Only(ctx)
	require.NoError(t, err)

	// Convert to UserInfo
	userInfo := ConvertUserToUserInfo(ctx, testUser)
	require.NotNil(t, userInfo)

	// Verify projects
	require.Len(t, userInfo.Projects, 2)

	// Check that both projects are present
	projectIDs := []int{userInfo.Projects[0].ProjectID.ID, userInfo.Projects[1].ProjectID.ID}
	require.ElementsMatch(t, []int{project1.ID, project2.ID}, projectIDs)
}

func TestAddUserToProject_Success(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project without roles
	isOwner := false
	scopes := []string{"read_project", "write_project"}
	userProject, err := userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, scopes, nil)

	require.NoError(t, err)
	require.NotNil(t, userProject)
	require.Equal(t, testUser.ID, userProject.UserID)
	require.Equal(t, testProject.ID, userProject.ProjectID)
	require.Equal(t, false, userProject.IsOwner)
	require.ElementsMatch(t, scopes, userProject.Scopes)
}

func TestAddUserToProject_WithRoles(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project roles
	projectRole1, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"manage_project"}).
		Save(ctx)
	require.NoError(t, err)

	projectRole2, err := client.Role.Create().
		SetName("Project Member").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"read_project"}).
		Save(ctx)
	require.NoError(t, err)

	// Add user to project with roles
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), client), owner.ID), owner)
	isOwner := true
	scopes := []string{"custom_scope"}
	roleIDs := []int{projectRole1.ID, projectRole2.ID}
	userProject, err := userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, scopes, roleIDs)

	require.NoError(t, err)
	require.NotNil(t, userProject)
	require.Equal(t, testUser.ID, userProject.UserID)
	require.Equal(t, testProject.ID, userProject.ProjectID)
	require.Equal(t, true, userProject.IsOwner)
	require.ElementsMatch(t, scopes, userProject.Scopes)

	// Verify roles were added to user
	updatedUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, updatedUser.Edges.Roles, 2)

	userRoleIDs := []int{updatedUser.Edges.Roles[0].ID, updatedUser.Edges.Roles[1].ID}
	require.ElementsMatch(t, roleIDs, userRoleIDs)
}

func TestAddUserToProject_WithNilOwner(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project with nil isOwner (should use default)
	userProject, err := userService.AddUserToProject(ctx, testUser.ID, testProject.ID, nil, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, userProject)
	require.Equal(t, testUser.ID, userProject.UserID)
	require.Equal(t, testProject.ID, userProject.ProjectID)
	// Default value for isOwner should be false
	require.Equal(t, false, userProject.IsOwner)
}

func TestAddUserToProject_DuplicateRelationship(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project first time
	isOwner := false
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, nil)
	require.NoError(t, err)

	// Try to add the same user to the same project again (should fail)
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, nil)
	require.Error(t, err)
}

func TestRemoveUserFromProject_Success(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project
	isOwner := false
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, nil)
	require.NoError(t, err)

	// Remove user from project
	err = userService.RemoveUserFromProject(ctx, testUser.ID, testProject.ID)
	require.NoError(t, err)

	// Verify the relationship no longer exists
	exists, err := client.UserProject.Query().
		Where(
			userproject.UserID(testUser.ID),
			userproject.ProjectID(testProject.ID),
		).
		Exist(ctx)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestRemoveUserFromProject_NotFound(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Try to remove a relationship that doesn't exist
	err = userService.RemoveUserFromProject(ctx, testUser.ID, testProject.ID)
	require.NoError(t, err)
}

func TestRemoveUserFromProject_WithRoles(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create project 1
	testProject1, err := client.Project.Create().
		SetName("Test Project 1").
		SetDescription("A test project 1").
		Save(ctx)
	require.NoError(t, err)

	// Create project 2
	testProject2, err := client.Project.Create().
		SetName("Test Project 2").
		SetDescription("A test project 2").
		Save(ctx)
	require.NoError(t, err)

	// Create project roles for project 1
	projectRole1, err := client.Role.Create().
		SetName("Project 1 Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject1.ID).
		SetScopes([]string{"manage_project_1"}).
		Save(ctx)
	require.NoError(t, err)

	// Create project roles for project 2
	projectRole2, err := client.Role.Create().
		SetName("Project 2 Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject2.ID).
		SetScopes([]string{"manage_project_2"}).
		Save(ctx)
	require.NoError(t, err)

	// Create a global role
	globalRole, err := client.Role.Create().
		SetName("Global Viewer").
		SetLevel(role.LevelSystem).
		SetProjectID(0).
		SetScopes([]string{"view_all"}).
		Save(ctx)
	require.NoError(t, err)

	// Add user to project 1 with role 1
	isOwner := false
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject1.ID, &isOwner, nil, []int{projectRole1.ID})
	require.NoError(t, err)

	// Add user to project 2 with role 2
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject2.ID, &isOwner, nil, []int{projectRole2.ID})
	require.NoError(t, err)

	// Assign global role to user
	err = testUser.Update().AddRoleIDs(globalRole.ID).Exec(ctx)
	require.NoError(t, err)

	// Verify initial state
	updatedUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, updatedUser.Edges.Roles, 3)

	// Remove user from project 1
	err = userService.RemoveUserFromProject(ctx, testUser.ID, testProject1.ID)
	require.NoError(t, err)

	// Verify UserProject 1 is gone
	exists, err := client.UserProject.Query().
		Where(
			userproject.UserID(testUser.ID),
			userproject.ProjectID(testProject1.ID),
		).
		Exist(ctx)
	require.NoError(t, err)
	require.False(t, exists)

	// Verify UserProject 2 STILL exists
	exists, err = client.UserProject.Query().
		Where(
			userproject.UserID(testUser.ID),
			userproject.ProjectID(testProject2.ID),
		).
		Exist(ctx)
	require.NoError(t, err)
	require.True(t, exists)

	// Verify roles: projectRole1 should be gone, projectRole2 and globalRole should remain
	finalUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, finalUser.Edges.Roles, 2)

	finalRoleIDs := make([]int, 0)
	for _, r := range finalUser.Edges.Roles {
		finalRoleIDs = append(finalRoleIDs, r.ID)
	}

	require.Contains(t, finalRoleIDs, projectRole2.ID)
	require.Contains(t, finalRoleIDs, globalRole.ID)
	require.NotContains(t, finalRoleIDs, projectRole1.ID)
}

func TestUpdateProjectUser_UpdateScopes(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project with initial scopes
	isOwner := false
	initialScopes := []string{"read_project"}
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, initialScopes, nil)
	require.NoError(t, err)

	// Update scopes
	newScopes := []string{"read_project", "write_project", "delete_project"}
	userProject, err := userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, newScopes, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, userProject)
	require.ElementsMatch(t, newScopes, userProject.Scopes)
}

func TestUpdateProjectUser_AddRoles(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project roles
	projectRole1, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"manage_project"}).
		Save(ctx)
	require.NoError(t, err)

	projectRole2, err := client.Role.Create().
		SetName("Project Member").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"read_project"}).
		Save(ctx)
	require.NoError(t, err)

	// Add user to project without roles
	isOwner := false
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, nil)
	// Add roles to project user
	addRoleIDs := []int{projectRole1.ID, projectRole2.ID}
	_, err = userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, nil, addRoleIDs, nil)
	require.NoError(t, err)

	// Verify roles were added
	updatedUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, updatedUser.Edges.Roles, 2)

	userRoleIDs := []int{updatedUser.Edges.Roles[0].ID, updatedUser.Edges.Roles[1].ID}
	require.ElementsMatch(t, addRoleIDs, userRoleIDs)
}

func TestUpdateProjectUser_RemoveRoles(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project roles
	projectRole1, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"manage_project"}).
		Save(ctx)
	require.NoError(t, err)

	projectRole2, err := client.Role.Create().
		SetName("Project Member").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"read_project"}).
		Save(ctx)
	require.NoError(t, err)

	// Add user to project with roles
	isOwner := false
	roleIDs := []int{projectRole1.ID, projectRole2.ID}
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, roleIDs)
	require.NoError(t, err)

	// Remove one role
	removeRoleIDs := []int{projectRole1.ID}
	_, err = userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, nil, nil, removeRoleIDs)
	require.NoError(t, err)

	// Verify only one role remains
	updatedUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, updatedUser.Edges.Roles, 1)
	require.Equal(t, projectRole2.ID, updatedUser.Edges.Roles[0].ID)
}

func TestUpdateProjectUser_AddAndRemoveRoles(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project roles
	projectRole1, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"manage_project"}).
		Save(ctx)
	require.NoError(t, err)

	projectRole2, err := client.Role.Create().
		SetName("Project Member").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"read_project"}).
		Save(ctx)
	require.NoError(t, err)

	projectRole3, err := client.Role.Create().
		SetName("Project Viewer").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"view_project"}).
		Save(ctx)
	require.NoError(t, err)

	// Add user to project with initial role
	isOwner := false
	roleIDs := []int{projectRole1.ID}
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, roleIDs)
	require.NoError(t, err)

	// Add new roles and remove the old one
	addRoleIDs := []int{projectRole2.ID, projectRole3.ID}
	removeRoleIDs := []int{projectRole1.ID}
	_, err = userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, nil, addRoleIDs, removeRoleIDs)
	require.NoError(t, err)

	// Verify roles were updated correctly
	updatedUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, updatedUser.Edges.Roles, 2)

	userRoleIDs := []int{updatedUser.Edges.Roles[0].ID, updatedUser.Edges.Roles[1].ID}
	require.ElementsMatch(t, []int{projectRole2.ID, projectRole3.ID}, userRoleIDs)
}

func TestUpdateProjectUser_NotFound(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Try to update a relationship that doesn't exist
	newScopes := []string{"read_project"}
	_, err = userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, newScopes, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to find user project relationship")
}

func TestUpdateProjectUser_UpdateScopesAndRoles(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("hashed-password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		SetDescription("A test project").
		Save(ctx)
	require.NoError(t, err)

	// Create project role
	projectRole, err := client.Role.Create().
		SetName("Project Admin").
		SetLevel(role.LevelProject).
		SetProjectID(testProject.ID).
		SetScopes([]string{"manage_project"}).
		Save(ctx)
	require.NoError(t, err)

	// Add user to project with initial scopes
	isOwner := false
	initialScopes := []string{"read_project"}
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, initialScopes, nil)
	require.NoError(t, err)

	// Update both scopes and roles
	newScopes := []string{"read_project", "write_project"}
	addRoleIDs := []int{projectRole.ID}
	userProject, err := userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, newScopes, addRoleIDs, nil)

	require.NoError(t, err)
	require.NotNil(t, userProject)
	require.ElementsMatch(t, newScopes, userProject.Scopes)

	// Verify role was added
	updatedUser, err := client.User.Query().
		Where(user.IDEQ(testUser.ID)).
		WithRoles().
		Only(ctx)
	require.NoError(t, err)
	require.Len(t, updatedUser.Edges.Roles, 1)
	require.Equal(t, projectRole.ID, updatedUser.Edges.Roles[0].ID)
}

func TestUpdateUser_CacheInvalidation(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Load user into cache
	cachedUser, err := userService.GetUserByID(ctx, testUser.ID)
	require.NoError(t, err)
	require.NotNil(t, cachedUser)

	// Verify user is in cache
	cacheKey := buildUserCacheKey(testUser.ID)
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.NoError(t, err, "User should be in cache")

	// Update user
	newEmail := "newemail@example.com"
	input := ent.UpdateUserInput{
		Email: &newEmail,
	}
	_, err = userService.UpdateUser(ctx, testUser.ID, input)
	require.NoError(t, err)

	// Verify cache was invalidated
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.Error(t, err, "User cache should be invalidated after update")
}

func TestUpdateUserStatusPermissions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		actorOwner  bool
		targetOwner bool
		targetScope string
		wantError   bool
	}{
		{name: "用户管理员不能停用系统所有者", targetOwner: true, wantError: true},
		{name: "用户管理员不能停用权限更高的用户", targetScope: "write_channels", wantError: true},
		{name: "用户管理员可以停用普通用户"},
		{name: "系统所有者可以停用普通用户", actorOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userService, client := setupTestUserService(t)
			defer client.Close()
			setupTestUserAPIKeyService(t, userService, client)
			seedCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
			actor, err := client.User.Create().SetEmail("status-admin@example.com").SetPassword("password").
				SetIsOwner(tc.actorOwner).SetScopes([]string{"read_users", "write_users"}).Save(seedCtx)
			require.NoError(t, err)
			targetScopes := []string{}
			if tc.targetScope != "" {
				targetScopes = append(targetScopes, tc.targetScope)
			}
			target, err := client.User.Create().SetEmail("status-target@example.com").SetPassword("password").
				SetIsOwner(tc.targetOwner).SetScopes(targetScopes).SetStatus(user.StatusActivated).Save(seedCtx)
			require.NoError(t, err)
			project, err := client.Project.Create().SetName("用户状态权限项目").Save(seedCtx)
			require.NoError(t, err)
			personalKey, err := client.APIKey.Create().SetKey("status-permissions-personal-key").SetName("个人密钥").
				SetType(apikey.TypePersonal).SetUser(target).SetProject(project).Save(seedCtx)
			require.NoError(t, err)

			ctx := contexts.WithUser(ent.NewContext(context.Background(), client), actor)
			_, err = userService.UpdateUserStatus(ctx, target.ID, user.StatusDeactivated)
			if tc.wantError {
				require.Error(t, err, "必须在停用账户和个人密钥前拒绝越权")
				require.Equal(t, user.StatusActivated, client.User.GetX(seedCtx, target.ID).Status)
				require.Equal(t, apikey.StatusEnabled, client.APIKey.GetX(seedCtx, personalKey.ID).Status)
			} else {
				require.NoError(t, err)
				require.Equal(t, user.StatusDeactivated, client.User.GetX(seedCtx, target.ID).Status)
				require.Equal(t, apikey.StatusDisabled, client.APIKey.GetX(seedCtx, personalKey.ID).Status)
			}
		})
	}
}

func TestUpdateUserStatus_CacheInvalidation(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()
	setupTestUserAPIKeyService(t, userService, client)

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)
	ctx = contexts.WithUser(ctx, createOwnerUser(t, ctx, client))

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("password").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Load user into cache
	_, err = userService.GetUserByID(ctx, testUser.ID)
	require.NoError(t, err)

	// Verify user is in cache
	cacheKey := buildUserCacheKey(testUser.ID)
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.NoError(t, err, "User should be in cache")

	// Update user status
	_, err = userService.UpdateUserStatus(ctx, testUser.ID, user.StatusDeactivated)
	require.NoError(t, err)

	// Verify cache was invalidated
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.Error(t, err, "User cache should be invalidated after status update")
}

func TestUpdateUserStatusDeactivatedDisablesOnlyPersonalAPIKeys(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()
	apiKeyService := setupTestUserAPIKeyService(t, userService, client)

	ctx := ent.NewContext(context.Background(), client)
	ctx = authz.WithTestBypass(ctx)
	ctx = contexts.WithUser(ctx, createOwnerUser(t, ctx, client))

	testUser, err := client.User.Create().
		SetEmail("deactivate@example.com").
		SetPassword("password").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	project, err := client.Project.Create().
		SetName("Deactivate User Project").
		Save(ctx)
	require.NoError(t, err)

	personalKey, err := client.APIKey.Create().
		SetKey("ah-deactivate-personal-key").
		SetName("Deactivate Personal Key").
		SetType(apikey.TypePersonal).
		SetUser(testUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	userKey, err := client.APIKey.Create().
		SetKey("ah-deactivate-user-key").
		SetName("Deactivate User Key").
		SetType(apikey.TypeUser).
		SetUser(testUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	serviceKey, err := client.APIKey.Create().
		SetKey("ah-deactivate-service-key").
		SetName("Deactivate Service Key").
		SetType(apikey.TypeServiceAccount).
		SetUser(testUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	cachedKey, err := apiKeyService.GetAPIKey(ctx, personalKey.Key)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, cachedKey.Status)

	updatedUser, err := userService.UpdateUserStatus(ctx, testUser.ID, user.StatusDeactivated)
	require.NoError(t, err)
	require.Equal(t, user.StatusDeactivated, updatedUser.Status)

	disabledPersonalKey, err := client.APIKey.Get(ctx, personalKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusDisabled, disabledPersonalKey.Status)

	unchangedUserKey, err := client.APIKey.Get(ctx, userKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, unchangedUserKey.Status)

	unchangedServiceKey, err := client.APIKey.Get(ctx, serviceKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, unchangedServiceKey.Status)

	refreshedKey, err := apiKeyService.GetAPIKey(ctx, personalKey.Key)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusDisabled, refreshedKey.Status)

	// Reactivating the user must not silently re-enable revoked personal keys.
	_, err = userService.UpdateUserStatus(ctx, testUser.ID, user.StatusActivated)
	require.NoError(t, err)
	personalKeyAfterReactivation, err := client.APIKey.Get(ctx, personalKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusDisabled, personalKeyAfterReactivation.Status)
}

func TestAddUserToProject_CacheInvalidation(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("password").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		Save(ctx)
	require.NoError(t, err)

	// Load user into cache
	_, err = userService.GetUserByID(ctx, testUser.ID)
	require.NoError(t, err)

	// Verify user is in cache
	cacheKey := buildUserCacheKey(testUser.ID)
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.NoError(t, err, "User should be in cache")

	// Add user to project
	isOwner := false
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, nil)
	require.NoError(t, err)

	// Verify cache was invalidated
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.Error(t, err, "User cache should be invalidated after adding to project")
}

func TestRemoveUserFromProject_CacheInvalidation(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("password").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project
	isOwner := false
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, nil, nil)
	require.NoError(t, err)

	// Load user into cache
	_, err = userService.GetUserByID(ctx, testUser.ID)
	require.NoError(t, err)

	// Verify user is in cache
	cacheKey := buildUserCacheKey(testUser.ID)
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.NoError(t, err, "User should be in cache")

	// Remove user from project
	err = userService.RemoveUserFromProject(ctx, testUser.ID, testProject.ID)
	require.NoError(t, err)

	// Verify cache was invalidated
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.Error(t, err, "User cache should be invalidated after removing from project")
}

func TestUpdateProjectUser_CacheInvalidation(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("password").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project
	isOwner := false
	initialScopes := []string{"read"}
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, initialScopes, nil)
	require.NoError(t, err)

	// Load user into cache
	_, err = userService.GetUserByID(ctx, testUser.ID)
	require.NoError(t, err)

	// Verify user is in cache
	cacheKey := buildUserCacheKey(testUser.ID)
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.NoError(t, err, "User should be in cache")

	// Update project user scopes
	newScopes := []string{"read", "write"}
	_, err = userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, nil, newScopes, nil, nil)
	require.NoError(t, err)

	// Verify cache was invalidated
	_, err = userService.UserCache.Get(ctx, cacheKey)
	require.Error(t, err, "User cache should be invalidated after updating project user")
}

func TestUserEditsPreserveConcurrentOwnership(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner *bool
	}{
		{"omitted", nil},
		{"unchanged", lo.ToPtr(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupTestUserService(t)
			defer db.Close()
			seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			project := db.Project.Create().SetName("current").SaveX(seed)
			manager := db.User.Create().SetEmail("manager@example.test").SetPassword("fixture").
				SetScopes([]string{"read_users", "write_users", "read_requests"}).SaveX(seed)
			target := db.User.Create().SetEmail("member@example.test").SetPassword("fixture").SaveX(seed)
			member := db.UserProject.Create().SetUserID(target.ID).SetProjectID(project.ID).SaveX(seed)
			ctx := contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), db), manager.ID), manager)
			ctx = contexts.WithProjectID(ctx, project.ID)

			// Interleave a grant after validation and immediately before each profile write.
			db.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
					client := ent.FromContext(ctx)
					switch mutation := m.(type) {
					case *ent.UserMutation:
						if _, set := mutation.FirstName(); set {
							client.User.UpdateOneID(target.ID).SetIsOwner(true).ExecX(seed)
						}
					case *ent.UserProjectMutation:
						if _, set := mutation.Scopes(); set {
							client.UserProject.UpdateOneID(member.ID).SetIsOwner(true).ExecX(seed)
						}
					}
					return next.Mutate(ctx, m)
				})
			})
			_, err := svc.UpdateProjectUser(ctx, target.ID, project.ID, tc.owner, []string{"read_requests"}, nil, nil)
			require.NoError(t, err)
			updated := db.UserProject.GetX(seed, member.ID)
			require.True(t, updated.IsOwner)
			require.Equal(t, []string{"read_requests"}, updated.Scopes)

			_, err = svc.UpdateUser(ctx, target.ID, ent.UpdateUserInput{IsOwner: tc.owner, FirstName: lo.ToPtr("Updated")})
			require.NoError(t, err)
			account := db.User.GetX(seed, target.ID)
			require.True(t, account.IsOwner)
			require.Equal(t, "Updated", account.FirstName)
		})
	}
}

func TestProjectMembershipReturnAfterSave(t *testing.T) {
	for _, operation := range []string{"add", "update"} {
		for _, mode := range []string{"standalone", "outer transaction", "transaction client only"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				svc, db := setupTestUserService(t)
				defer db.Close()
				seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
				owner := createOwnerUser(t, seed, db)
				target := db.User.Create().SetEmail("member@example.test").SetPassword("fixture").SaveX(seed)
				project := db.Project.Create().SetName("current").SaveX(seed)
				if operation == "update" {
					db.UserProject.Create().SetProjectID(project.ID).SetUserID(target.ID).SaveX(seed)
				}
				ctx := contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), db), owner.ID), owner)
				ctx = contexts.WithProjectID(ctx, project.ID)
				if mode != "standalone" {
					tx, err := db.Tx(ctx)
					require.NoError(t, err)
					defer func() {
						require.NoError(t, tx.Rollback())
						if operation == "add" {
							require.Zero(t, db.UserProject.Query().CountX(seed))
						} else {
							stored := db.UserProject.Query().OnlyX(seed)
							require.False(t, stored.IsOwner)
							require.Empty(t, stored.Scopes)
						}
					}()
					ctx = ent.NewContext(ctx, tx.Client())
					if mode == "outer transaction" {
						ctx = ent.NewTxContext(ctx, tx)
					}
				}

				var member *ent.UserProject
				var err error
				scopes := []string{"read_requests"}
				if operation == "add" {
					member, err = svc.AddUserToProject(ctx, target.ID, project.ID, lo.ToPtr(true), scopes, nil)
				} else {
					member, err = svc.UpdateProjectUser(ctx, target.ID, project.ID, lo.ToPtr(true), scopes, nil, nil)
				}
				require.NoError(t, err)
				require.True(t, member.IsOwner)
				require.Equal(t, scopes, member.Scopes)

				// The outer transaction holds SQLite's only connection. An early
				// unwrap would block the edge query on a second connection.
				readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				user, err := member.QueryUser().Only(readCtx)
				require.NoError(t, err)
				require.Equal(t, target.ID, user.ID)
				parent, err := member.QueryProject().Only(readCtx)
				require.NoError(t, err)
				require.Equal(t, project.ID, parent.ID)
			})
		}
	}
}

func TestUpdateProjectUser_OwnerWithoutSystemWrite(t *testing.T) {
	svc, db := setupTestUserService(t)
	defer db.Close()
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	project := db.Project.Create().SetName("current").SaveX(seed)
	owner := db.User.Create().SetEmail("owner@example.test").SetPassword("fixture").SaveX(seed)
	ownership := db.UserProject.Create().SetUserID(owner.ID).SetProjectID(project.ID).SetIsOwner(true).SaveX(seed)
	owner.Edges.ProjectUsers = []*ent.UserProject{ownership}
	target := db.User.Create().SetEmail("member@example.test").SetPassword("fixture").SaveX(seed)
	reader := db.Role.Create().SetName("reader").SetLevel(role.LevelProject).SetProjectID(project.ID).SaveX(seed)
	ctx := contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), db), owner.ID), owner)
	ctx = contexts.WithProjectID(ctx, project.ID)

	member, err := svc.AddUserToProject(ctx, target.ID, project.ID, lo.ToPtr(true), nil, nil)
	require.NoError(t, err)
	require.True(t, db.UserProject.GetX(seed, member.ID).IsOwner)
	_, err = svc.UpdateProjectUser(ctx, target.ID, project.ID, lo.ToPtr(false), nil, nil, nil)
	require.NoError(t, err)
	require.False(t, db.UserProject.GetX(seed, member.ID).IsOwner)

	// Role assignments also require a write to the system user.
	_, err = svc.UpdateProjectUser(ctx, target.ID, project.ID, lo.ToPtr(true), []string{"read_requests"}, []int{reader.ID}, nil)
	require.Error(t, err)
	stored := db.UserProject.GetX(seed, member.ID)
	require.False(t, stored.IsOwner)
	require.Empty(t, stored.Scopes)
	require.Empty(t, target.QueryRoles().IDsX(seed))
}

func TestUpdateProjectUser_UpdateIsOwner_Success(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create owner user for permission checks
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	// Create a regular user
	testUser, err := client.User.Create().
		SetEmail("user@example.com").
		SetPassword("password").
		SetFirstName("Test").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		Save(ctx)
	require.NoError(t, err)

	// Add user to project as non-owner
	isOwner := false
	initialScopes := []string{"read_project"}
	_, err = userService.AddUserToProject(ctx, testUser.ID, testProject.ID, &isOwner, initialScopes, nil)
	require.NoError(t, err)

	// Verify initial state
	userProject, err := client.UserProject.Query().
		Where(
			userproject.UserID(testUser.ID),
			userproject.ProjectID(testProject.ID),
		).
		Only(ctx)
	require.NoError(t, err)
	require.False(t, userProject.IsOwner)

	// Update isOwner to true
	newIsOwner := true
	updatedUserProject, err := userService.UpdateProjectUser(ctx, testUser.ID, testProject.ID, &newIsOwner, nil, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, updatedUserProject)
	require.True(t, updatedUserProject.IsOwner)

	// Verify the update persisted
	userProject, err = client.UserProject.Query().
		Where(
			userproject.UserID(testUser.ID),
			userproject.ProjectID(testProject.ID),
		).
		Only(ctx)
	require.NoError(t, err)
	require.True(t, userProject.IsOwner)
}

func TestUpdateProjectUser_UpdateIsOwner_PermissionDenied(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()

	ctx := context.Background()
	ctx = ent.NewContext(ctx, client)
	ctx = authz.WithTestBypass(ctx)

	// Create a regular user who will try to update isOwner
	regularUser, err := client.User.Create().
		SetEmail("regular@example.com").
		SetPassword("password").
		SetFirstName("Regular").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create another user to be updated
	targetUser, err := client.User.Create().
		SetEmail("target@example.com").
		SetPassword("password").
		SetFirstName("Target").
		SetLastName("User").
		SetStatus(user.StatusActivated).
		Save(ctx)
	require.NoError(t, err)

	// Create a project
	testProject, err := client.Project.Create().
		SetName("Test Project").
		Save(ctx)
	require.NoError(t, err)

	// Add both users to the project
	isOwner := false
	initialScopes := []string{"read_project"}
	_, err = userService.AddUserToProject(ctx, regularUser.ID, testProject.ID, &isOwner, initialScopes, nil)
	require.NoError(t, err)
	_, err = userService.AddUserToProject(ctx, targetUser.ID, testProject.ID, &isOwner, initialScopes, nil)
	require.NoError(t, err)

	// Set the context to the regular user (not an owner)
	ctx = contexts.WithUser(ctx, regularUser)

	// Try to update target user's isOwner to true (should fail)
	newIsOwner := true
	_, err = userService.UpdateProjectUser(ctx, targetUser.ID, testProject.ID, &newIsOwner, nil, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "permission denied")

	// Verify the isOwner was not updated
	userProject, err := client.UserProject.Query().
		Where(
			userproject.UserID(targetUser.ID),
			userproject.ProjectID(testProject.ID),
		).
		Only(ctx)
	require.NoError(t, err)
	require.False(t, userProject.IsOwner)
}

func TestDeleteUserArchivesOnlyPersonalAPIKeysAndInvalidatesCache(t *testing.T) {
	userService, client := setupTestUserService(t)
	defer client.Close()
	apiKeyService := setupTestUserAPIKeyService(t, userService, client)

	ctx := ent.NewContext(context.Background(), client)
	ctx = authz.WithTestBypass(ctx)
	owner := createOwnerUser(t, ctx, client)
	ctx = contexts.WithUser(ctx, owner)

	targetUser, err := client.User.Create().
		SetEmail("target@example.com").
		SetPassword("password").
		Save(ctx)
	require.NoError(t, err)

	otherUser, err := client.User.Create().
		SetEmail("other@example.com").
		SetPassword("password").
		Save(ctx)
	require.NoError(t, err)

	project, err := client.Project.Create().
		SetName("Test Project").
		Save(ctx)
	require.NoError(t, err)

	targetKey, err := client.APIKey.Create().
		SetKey("ah-target-key").
		SetName("Target Key").
		SetType(apikey.TypePersonal).
		SetUser(targetUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	disabledPersonalKey, err := client.APIKey.Create().
		SetKey("ah-target-disabled-personal-key").
		SetName("Target Disabled Personal Key").
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusDisabled).
		SetUser(targetUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	targetUserKey, err := client.APIKey.Create().
		SetKey("ah-target-user-key").
		SetName("Target User Key").
		SetType(apikey.TypeUser).
		SetUser(targetUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	targetServiceKey, err := client.APIKey.Create().
		SetKey("ah-target-service-key").
		SetName("Target Service Key").
		SetType(apikey.TypeServiceAccount).
		SetUser(targetUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	otherKey, err := client.APIKey.Create().
		SetKey("ah-other-key").
		SetName("Other Key").
		SetUser(otherUser).
		SetProject(project).
		Save(ctx)
	require.NoError(t, err)

	// Prime the cache with the enabled value before deleting the user.
	cachedKey, err := apiKeyService.GetAPIKey(ctx, targetKey.Key)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, cachedKey.Status)

	require.NoError(t, userService.DeleteUser(ctx, targetUser.ID))

	archivedKey, err := client.APIKey.Get(ctx, targetKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusArchived, archivedKey.Status)

	archivedDisabledKey, err := client.APIKey.Get(ctx, disabledPersonalKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusArchived, archivedDisabledKey.Status)

	userKey, err := client.APIKey.Get(ctx, targetUserKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, userKey.Status)

	serviceKey, err := client.APIKey.Get(ctx, targetServiceKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, serviceKey.Status)

	unrelatedKey, err := client.APIKey.Get(ctx, otherKey.ID)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusEnabled, unrelatedKey.Status)

	// A read immediately after deletion must not return the stale enabled cache entry.
	refreshedKey, err := apiKeyService.GetAPIKey(ctx, targetKey.Key)
	require.NoError(t, err)
	require.Equal(t, apikey.StatusArchived, refreshedKey.Status)

	authService := &AuthService{APIKeyService: apiKeyService}
	_, err = authService.AuthenticateAPIKey(ctx, targetKey.Key)
	require.ErrorContains(t, err, "api key not enabled")
}
