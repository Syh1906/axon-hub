package biz

import (
	"context"
	"fmt"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/role"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/ent/userproject"
)

func TestUserLanguagePreferenceReadOnlyAccount(t *testing.T) {
	svc, client := setupTestUserService(t)
	defer client.Close()
	seed := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	actor := client.User.Create().SetEmail("language@example.test").SetPassword("fixture").
		SetScopes([]string{"read_requests"}).SaveX(seed)
	require.Equal(t, "auto", actor.PreferLanguage)
	// A persisted cache from before the reset must not override the migrated row.
	stale := *actor
	stale.PreferLanguage = "en"
	require.NoError(t, svc.UserCache.Set(seed, fmt.Sprintf("user:%d", actor.ID), stale))
	loaded, err := svc.GetUserByID(seed, actor.ID)
	require.NoError(t, err)
	require.Equal(t, "auto", loaded.PreferLanguage)
	ctx := contexts.WithUser(ent.NewContext(t.Context(), client), actor)
	ctx, err = authz.WithPrincipal(ctx, authz.Principal{Type: authz.PrincipalTypeUser, UserID: &actor.ID})
	require.NoError(t, err)
	for _, language := range []string{"zh", "en", "auto"} {
		updated, err := svc.UpdateOwnProfile(ctx, ent.UpdateUserInput{PreferLanguage: lo.ToPtr(language)})
		require.NoError(t, err)
		require.Equal(t, language, updated.PreferLanguage)
		loaded, err := svc.GetUserByID(seed, actor.ID)
		require.NoError(t, err)
		require.Equal(t, language, loaded.PreferLanguage)
		require.Equal(t, []string{"read_requests"}, loaded.Scopes)
		require.False(t, loaded.IsOwner)
	}
}

func TestCreateUserGrantPermissions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		actorOwner bool
		scope      string
		roleScope  string
		wantError  bool
	}{
		{name: "不能直接授予自己没有的权限", scope: "write_channels", wantError: true},
		{name: "不能通过角色授予自己没有的权限", roleScope: "write_channels", wantError: true},
		{name: "可以授予自己持有的直接权限", scope: "read_users"},
		{name: "可以授予自己持有的角色权限", roleScope: "read_users"},
		{name: "所有者可以授予直接权限和角色", actorOwner: true, scope: "write_channels", roleScope: "write_roles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := setupTestUserService(t)
			defer client.Close()
			seedCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
			actor := client.User.Create().SetEmail("create-admin@example.com").SetPassword("password").
				SetIsOwner(tc.actorOwner).SetScopes([]string{"read_users", "write_users"}).SaveX(seedCtx)
			input := ent.CreateUserInput{Email: "new-user@example.com", Password: "test-password"}
			if tc.scope != "" {
				input.Scopes = []string{tc.scope}
			}
			if tc.roleScope != "" {
				grantRole := client.Role.Create().SetName("待授予角色").SetScopes([]string{tc.roleScope}).SaveX(seedCtx)
				input.RoleIDs = []int{grantRole.ID}
			}

			ctx := contexts.WithUser(ent.NewContext(context.Background(), client), actor)
			created, err := svc.CreateUser(ctx, input)
			if tc.wantError {
				require.ErrorContains(t, err, "permission denied")
				require.Nil(t, created)
				require.False(t, client.User.Query().Where(user.EmailEQ(input.Email)).ExistX(seedCtx), "拒绝授权不能留下新账户")
				return
			}
			require.NoError(t, err)
			require.ElementsMatch(t, input.Scopes, created.Scopes)
			roles, err := created.QueryRoles().IDs(seedCtx)
			require.NoError(t, err)
			require.ElementsMatch(t, input.RoleIDs, roles)
		})
	}
}

func TestUpdateUserPermissionEscalation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		actorOwner  bool
		targetOwner bool
		self        bool
		input       ent.UpdateUserInput
		wantError   bool
	}{
		{name: "不能将自己设为系统所有者", self: true, input: ent.UpdateUserInput{IsOwner: lo.ToPtr(true)}, wantError: true},
		{name: "不能将其他账户设为系统所有者", input: ent.UpdateUserInput{IsOwner: lo.ToPtr(true)}, wantError: true},
		{name: "追加权限也不能超出自己持有的权限", self: true, input: ent.UpdateUserInput{AppendScopes: []string{"write_channels"}}, wantError: true},
		{name: "普通账户表单可保留非所有者状态", input: ent.UpdateUserInput{IsOwner: lo.ToPtr(false), FirstName: lo.ToPtr("修改后")}},
		{name: "可以追加自己持有的权限", input: ent.UpdateUserInput{AppendScopes: []string{"read_users"}}},
		{name: "所有者可以设置其他系统所有者", actorOwner: true, input: ent.UpdateUserInput{IsOwner: lo.ToPtr(true)}},
		{name: "系统所有者可以撤销所有权", actorOwner: true, targetOwner: true, input: ent.UpdateUserInput{IsOwner: lo.ToPtr(false)}},
		{name: "用户管理员不能撤销系统所有权", targetOwner: true, input: ent.UpdateUserInput{IsOwner: lo.ToPtr(false), FirstName: lo.ToPtr("修改后")}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := setupTestUserService(t)
			defer client.Close()
			seedCtx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
			actor := client.User.Create().SetEmail("edit-admin@example.com").SetPassword("password").
				SetIsOwner(tc.actorOwner).SetScopes([]string{"read_users", "write_users"}).SaveX(seedCtx)
			target := actor
			if !tc.self {
				target = client.User.Create().SetEmail("edit-target@example.com").SetPassword("password").SetIsOwner(tc.targetOwner).SaveX(seedCtx)
			}
			ctx := contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), client), actor.ID), actor)
			updated, err := svc.UpdateUser(ctx, target.ID, tc.input)
			if tc.wantError {
				require.ErrorContains(t, err, "permission denied")
				require.Nil(t, updated)
				unchanged := client.User.GetX(seedCtx, target.ID)
				require.Equal(t, target.IsOwner, unchanged.IsOwner)
				require.Equal(t, target.FirstName, unchanged.FirstName)
				require.ElementsMatch(t, target.Scopes, unchanged.Scopes)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, updated)
			stored := client.User.GetX(seedCtx, target.ID)
			if tc.input.IsOwner != nil {
				require.Equal(t, *tc.input.IsOwner, stored.IsOwner)
			}
			if tc.input.FirstName != nil {
				require.Equal(t, *tc.input.FirstName, stored.FirstName)
			}
			for _, scope := range tc.input.AppendScopes {
				require.Contains(t, stored.Scopes, scope)
			}
		})
	}
}

func TestProjectOwnershipPermissions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		systemOwner  bool
		projectOwner bool
		otherOwner   bool
		plugin       bool
		allowed      bool
	}{
		{name: "user manager"},
		{name: "owner of a different project", otherOwner: true},
		{name: "delegated system owner", systemOwner: true, plugin: true},
		{name: "project owner", projectOwner: true, allowed: true},
		{name: "system owner", systemOwner: true, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupTestUserService(t)
			defer db.Close()
			seed := authz.WithTestBypass(ent.NewContext(t.Context(), db))
			project := db.Project.Create().SetName("current").SaveX(seed)
			other := db.Project.Create().SetName("other").SaveX(seed)
			grants := []string{"read_users", "write_users", "read_requests"}
			actor := db.User.Create().SetEmail("manager@example.test").SetPassword("fixture").
				SetScopes(grants).SetIsOwner(tc.systemOwner).SaveX(seed)
			db.UserProject.Create().SetUserID(actor.ID).SetProjectID(project.ID).SetIsOwner(tc.projectOwner).SaveX(seed)
			db.UserProject.Create().SetUserID(actor.ID).SetProjectID(other.ID).SetIsOwner(tc.otherOwner).SaveX(seed)
			actor = db.User.Query().Where(user.ID(actor.ID)).WithProjectUsers().OnlyX(seed)
			ctx := contexts.WithUser(authz.NewUserContext(ent.NewContext(t.Context(), db), actor.ID), actor)
			ctx = contexts.WithProjectID(ctx, project.ID)
			if tc.plugin {
				var err error
				ctx, err = authz.DelegatePlugin(ctx, 1, grants)
				require.NoError(t, err)
			}

			target := db.User.Create().SetEmail("member@example.test").SetPassword("fixture").SaveX(seed)
			reader := db.Role.Create().SetName("reader").SetLevel(role.LevelProject).SetProjectID(project.ID).
				SetScopes([]string{"read_requests"}).SaveX(seed)
			member := db.UserProject.Query().Where(userproject.UserID(target.ID), userproject.ProjectID(project.ID))
			_, err := svc.AddUserToProject(ctx, target.ID, project.ID, lo.ToPtr(true), []string{"read_requests"}, []int{reader.ID})
			if tc.allowed {
				require.NoError(t, err)
				require.True(t, member.Clone().OnlyX(seed).IsOwner)
				require.Equal(t, []int{reader.ID}, target.QueryRoles().IDsX(seed))
			} else {
				require.Error(t, err)
				require.False(t, member.Clone().ExistX(seed))
				require.Empty(t, target.QueryRoles().IDsX(seed))
				db.UserProject.Create().SetUserID(target.ID).SetProjectID(project.ID).SaveX(seed)
			}

			for _, value := range []bool{false, true} {
				stored := member.Clone().OnlyX(seed)
				stored.Update().SetIsOwner(!value).SetScopes([]string{"read_users"}).ExecX(seed)
				target.Update().ClearRoles().ExecX(seed)
				_, err = svc.UpdateProjectUser(ctx, target.ID, project.ID, &value, []string{"read_requests"}, []int{reader.ID}, nil)
				after := db.UserProject.GetX(seed, stored.ID)
				if tc.allowed {
					require.NoError(t, err)
					require.Equal(t, value, after.IsOwner)
					require.Equal(t, []string{"read_requests"}, after.Scopes)
					require.Equal(t, []int{reader.ID}, target.QueryRoles().IDsX(seed))
				} else {
					require.Error(t, err)
					require.Equal(t, !value, after.IsOwner)
					require.Equal(t, []string{"read_users"}, after.Scopes)
					require.Empty(t, target.QueryRoles().IDsX(seed))
				}
			}
		})
	}
}
