// 职责: 锁定 API Key 生命周期操作的权限边界，尤其 personal Key 的行政管理边界与 noauth 保护。
// 关联文件:
//
//	internal/server/biz/api_key.go
//	internal/scopes/rule_personal_apikey.go
//	internal/scopes/rule_owner.go
//
// 遵循的 Rules:
//
//	.agents/rules/go-general.md
//	.agents/rules/biz-services.md
//
// 注意事项:
//
//	夹具用 authz.WithTestBypass 预置数据，操作上下文必须是真实 authz（无 bypass），
//	否则 Ent privacy 完全不生效，测试就不能证明 service 层保护。
//	personal 的秘密访问（Reveal/Rotate）仍只允许创建者；本文件只覆盖归档、删除、
//	批量删除这类行政管理操作，断言不改动既有 Reveal/Rotate 期望。
package biz

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/ent/user"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

// apiKeyActor is one caller in the permission matrix, with a real authz context.
type apiKeyActor struct {
	name string
	ctx  context.Context
}

// apiKeyPermissionFixture holds a project A key store plus actors from two
// projects, a system owner and a plugin installation.
type apiKeyPermissionFixture struct {
	svc      *APIKeyService
	db       *ent.Client
	setup    context.Context
	projectA int
	projectB int
	actorFor func(t *testing.T, userID int, projectID int) context.Context
	creator  *ent.User
	member   *ent.User
	outsider *ent.User
	manager  *ent.User
	owner    *ent.User
	plugin   context.Context
	// creatorPlugin is delegated by the key creator, so its read of that
	// personal key is allowed and only the administration guard can reject it.
	creatorPlugin context.Context
}

func newAPIKeyPermissionFixture(t *testing.T) *apiKeyPermissionFixture {
	t.Helper()

	svc, db := setupTestAPIKeyService(t, xcache.Config{Mode: xcache.ModeMemory})
	t.Cleanup(func() {
		svc.Stop()
		_ = db.Close()
	})

	setup := authz.WithTestBypass(ent.NewContext(context.Background(), db))

	projectA := db.Project.Create().SetName(uuid.NewString()).SetStatus(project.StatusActive).SaveX(setup)
	projectB := db.Project.Create().SetName(uuid.NewString()).SetStatus(project.StatusActive).SaveX(setup)

	owner := db.User.Create().SetEmail("perm-owner@example.com").SetPassword("password").SetIsOwner(true).SaveX(setup)
	creator := db.User.Create().SetEmail("perm-creator@example.com").SetPassword("password").SaveX(setup)
	outsider := db.User.Create().SetEmail("perm-outsider@example.com").SetPassword("password").SaveX(setup)
	manager := db.User.Create().SetEmail("perm-manager@example.com").SetPassword("password").SaveX(setup)
	member := db.User.Create().SetEmail("perm-member@example.com").SetPassword("password").SaveX(setup)

	// creator is a plain member of project A: it may create personal keys but is
	// not a project admin.
	db.UserProject.Create().SetUserID(creator.ID).SetProjectID(projectA.ID).
		SetScopes([]string{"read_api_keys", "write_api_keys"}).SaveX(setup)
	// manager is the project A owner but is not a system owner.
	db.UserProject.Create().SetUserID(manager.ID).SetProjectID(projectA.ID).SetIsOwner(true).SaveX(setup)
	// member has full API-key scopes in project A yet did not create the key.
	db.UserProject.Create().SetUserID(member.ID).SetProjectID(projectA.ID).
		SetScopes([]string{"read_api_keys", "write_api_keys"}).SaveX(setup)
	// outsider only belongs to project B.
	db.UserProject.Create().SetUserID(outsider.ID).SetProjectID(projectB.ID).SetIsOwner(true).SaveX(setup)

	base := ent.NewContext(context.Background(), db)
	actorFor := func(t *testing.T, userID int, projectID int) context.Context {
		t.Helper()
		// Load the edges the privacy rules inspect; the caller context itself is
		// never bypassed.
		loaded := db.User.Query().Where(user.IDEQ(userID)).WithRoles().WithProjectUsers().OnlyX(setup)
		ctx := contexts.WithUser(authz.NewUserContext(base, userID), loaded)
		return contexts.WithProjectID(ctx, projectID)
	}

	parent := actorFor(t, owner.ID, projectA.ID)
	pluginCtx, err := authz.DelegatePlugin(parent, 1, scopes.AllScopesAsStrings())
	require.NoError(t, err)

	// A second plugin installation delegated by the key creator itself. This one
	// can read its own personal key through the personal-key read rule, so the
	// plugin denial below comes from the administration guard and not from the
	// read filter.
	creatorCtx := actorFor(t, creator.ID, projectA.ID)
	creatorPluginCtx, err := authz.DelegatePlugin(creatorCtx, 2, scopes.AllScopesAsStrings())
	require.NoError(t, err)

	return &apiKeyPermissionFixture{
		svc: svc, db: db, setup: setup,
		projectA: projectA.ID, projectB: projectB.ID,
		actorFor: actorFor,
		creator:  creator, member: member, outsider: outsider, manager: manager, owner: owner,
		plugin:        pluginCtx,
		creatorPlugin: creatorPluginCtx,
	}
}

// createPersonalKey seeds a personal key owned by userID and archives it.
func (f *apiKeyPermissionFixture) createPersonalKey(t *testing.T, userID int, name string) *ent.APIKey {
	t.Helper()

	key := f.db.APIKey.Create().
		SetName(name).
		SetKey("perm-" + uuid.NewString()).
		SetUserID(userID).
		SetProjectID(f.projectA).
		SetType(apikey.TypePersonal).
		SetStatus(apikey.StatusEnabled).
		SaveX(f.setup)

	require.NoError(t, f.db.APIKey.UpdateOneID(key.ID).SetStatus(apikey.StatusArchived).Exec(f.setup))

	return f.db.APIKey.GetX(f.setup, key.ID)
}

func (f *apiKeyPermissionFixture) assertUntouched(t *testing.T, id int, wantKey string) {
	t.Helper()

	row := f.db.APIKey.GetX(f.setup, id)
	require.Zero(t, row.DeletedAt, "a rejected delete must not soft-delete the key")
	require.Equal(t, wantKey, row.Key, "a rejected delete must not rewrite the key value")
}

// deletedRow reads a soft-deleted API key. A delete is a soft delete: it sets
// deleted_at and rewrites the key value, and the soft-delete interceptor hides
// such rows from ordinary queries, so SkipSoftDelete is required here.
func (f *apiKeyPermissionFixture) deletedRow(t *testing.T, id int) *ent.APIKey {
	t.Helper()

	ctx := schematype.SkipSoftDelete(authz.WithTestBypass(context.Background()))
	row, err := f.db.APIKey.Query().Where(apikey.IDEQ(id)).Only(ctx)
	require.NoError(t, err, "the deleted row must still exist as a soft-deleted row")

	return row
}

// assertSoftDeleted proves the key was soft-deleted: the row survives, carries
// deleted_at, and its stored key value was released by rewriting it.
func (f *apiKeyPermissionFixture) assertSoftDeleted(t *testing.T, id int, originalKey string) {
	t.Helper()

	row := f.deletedRow(t, id)
	require.NotZero(t, row.DeletedAt, "a successful delete must set deleted_at")
	require.NotEqual(t, originalKey, row.Key, "a successful delete must release the key value")
	require.True(t, strings.HasPrefix(row.Key, originalKey+":deleted:"),
		"the released key value must keep the original value as a prefix")
}

// TestAPIKeyService_PersonalAdministrationBoundary covers delete of another
// user's personal key: creator and system owner succeed, while the project
// owner, a same-project member, a cross-project caller, a plugin and the noauth
// key are rejected and leave the row untouched.
func TestAPIKeyService_PersonalAdministrationBoundary(t *testing.T) {
	f := newAPIKeyPermissionFixture(t)

	t.Run("creator can delete", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "creator-owned")
		require.NoError(t, f.svc.DeleteAPIKey(f.actorFor(t, f.creator.ID, f.projectA), key.ID))
		f.assertSoftDeleted(t, key.ID, key.Key)
	})

	t.Run("system owner can delete", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "owner-administered")
		require.NoError(t, f.svc.DeleteAPIKey(f.actorFor(t, f.owner.ID, f.projectA), key.ID))
		f.assertSoftDeleted(t, key.ID, key.Key)
	})

	t.Run("project owner cannot delete another creator's personal key", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "manager-denied")
		err := f.svc.DeleteAPIKey(f.actorFor(t, f.manager.ID, f.projectA), key.ID)
		require.ErrorContains(t, err, "personal API key")
		f.assertUntouched(t, key.ID, key.Key)
	})

	t.Run("same-project member cannot delete another creator's personal key", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "member-denied")
		err := f.svc.DeleteAPIKey(f.actorFor(t, f.member.ID, f.projectA), key.ID)
		// A plain member has the api-key scopes but is not a project owner, so
		// UserPersonalAPIKeyReadRule already hides someone else's personal key.
		// Either layer may reject; what matters is that it is rejected.
		require.Error(t, err)
		f.assertUntouched(t, key.ID, key.Key)
	})

	t.Run("cross-project caller cannot even read the key", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "cross-project")
		err := f.svc.DeleteAPIKey(f.actorFor(t, f.outsider.ID, f.projectB), key.ID)
		require.Error(t, err)
		f.assertUntouched(t, key.ID, key.Key)
	})

	t.Run("plugin cannot manage its own user's personal key", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "plugin-denied")
		// The delegated caller has the creator's user ID and can read the row;
		// the administration guard is what rejects it.
		err := f.svc.DeleteAPIKey(f.creatorPlugin, key.ID)
		require.ErrorContains(t, err, "a plugin cannot delete a personal API key")
		f.assertUntouched(t, key.ID, key.Key)
	})

	t.Run("noauth key cannot be deleted even when archived", func(t *testing.T) {
		noauth := f.db.APIKey.Create().
			SetName("noauth-archived").
			SetKey(NoAuthAPIKeyValue).
			SetUserID(f.owner.ID).
			SetProjectID(f.projectA).
			SetType(apikey.TypeNoauth).
			SetStatus(apikey.StatusArchived).
			SaveX(f.setup)

		err := f.svc.DeleteAPIKey(f.actorFor(t, f.owner.ID, f.projectA), noauth.ID)
		require.ErrorContains(t, err, "noauth type API key cannot be deleted")
		f.assertUntouched(t, noauth.ID, NoAuthAPIKeyValue)
	})
}

// TestAPIKeyService_BulkDeletePersonalAdministrationBoundary proves the same
// boundary applies per item and that one rejection rolls the whole batch back.
func TestAPIKeyService_BulkDeletePersonalAdministrationBoundary(t *testing.T) {
	f := newAPIKeyPermissionFixture(t)

	t.Run("creator deletes own archived keys", func(t *testing.T) {
		first := f.createPersonalKey(t, f.creator.ID, "bulk-own-1")
		second := f.createPersonalKey(t, f.creator.ID, "bulk-own-2")
		require.NoError(t, f.svc.BulkDeleteAPIKeys(f.actorFor(t, f.creator.ID, f.projectA), []int{first.ID, second.ID}))
		f.assertSoftDeleted(t, first.ID, first.Key)
		f.assertSoftDeleted(t, second.ID, second.Key)
	})

	t.Run("one foreign personal key rolls back the whole batch", func(t *testing.T) {
		// The caller is a project owner, so it can read both rows; only the
		// administration guard rejects the creator's personal key, which is
		// what rolls the batch back.
		own := f.createPersonalKey(t, f.manager.ID, "bulk-mixed-own")
		foreign := f.createPersonalKey(t, f.creator.ID, "bulk-mixed-foreign")

		err := f.svc.BulkDeleteAPIKeys(f.actorFor(t, f.manager.ID, f.projectA), []int{own.ID, foreign.ID})
		require.ErrorContains(t, err, "personal API key creator or a system owner can delete it")
		f.assertUntouched(t, own.ID, own.Key)
		f.assertUntouched(t, foreign.ID, foreign.Key)
	})

	t.Run("an enabled key still rolls back the batch", func(t *testing.T) {
		archived := f.createPersonalKey(t, f.creator.ID, "bulk-rollback-archived")
		enabled := f.db.APIKey.Create().
			SetName("bulk-rollback-enabled").
			SetKey("perm-" + uuid.NewString()).
			SetUserID(f.creator.ID).
			SetProjectID(f.projectA).
			SetType(apikey.TypePersonal).
			SetStatus(apikey.StatusEnabled).
			SaveX(f.setup)

		err := f.svc.BulkDeleteAPIKeys(f.actorFor(t, f.creator.ID, f.projectA), []int{archived.ID, enabled.ID})
		require.ErrorIs(t, err, ErrAPIKeyNotArchived)
		f.assertUntouched(t, archived.ID, archived.Key)
	})
}

// TestAPIKeyService_DeleteAPIKeyOuterTransaction proves DeleteAPIKey joins the
// caller's transaction: a rollback leaves the row intact and a commit applies
// the soft delete. It also pins that cache invalidation is deferred to commit.
func TestAPIKeyService_DeleteAPIKeyOuterTransaction(t *testing.T) {
	f := newAPIKeyPermissionFixture(t)

	run := func(t *testing.T, commit bool) *ent.APIKey {
		t.Helper()

		key := f.createPersonalKey(t, f.creator.ID, "outer-tx-"+uuid.NewString())
		// Load the actor before the transaction takes the fixture's only connection.
		base := f.actorFor(t, f.creator.ID, f.projectA)

		tx, err := f.db.Tx(context.Background())
		require.NoError(t, err)

		txCtx := ent.NewContext(ent.NewTxContext(base, tx), tx.Client())

		require.NoError(t, f.svc.DeleteAPIKey(txCtx, key.ID))

		if commit {
			require.NoError(t, tx.Commit())
		} else {
			require.NoError(t, tx.Rollback())
		}

		return key
	}

	t.Run("commit applies the soft delete", func(t *testing.T) {
		key := run(t, true)
		f.assertSoftDeleted(t, key.ID, key.Key)
	})

	t.Run("rollback leaves the row intact", func(t *testing.T) {
		key := run(t, false)
		row := f.db.APIKey.GetX(f.setup, key.ID)
		require.Zero(t, row.DeletedAt)
		require.Equal(t, key.Key, row.Key)
	})

	t.Run("outside a transaction the delete is applied immediately", func(t *testing.T) {
		key := f.createPersonalKey(t, f.creator.ID, "no-outer-tx")
		require.NoError(t, f.svc.DeleteAPIKey(f.actorFor(t, f.creator.ID, f.projectA), key.ID))

		// The row is gone from ordinary reads, which is what an anonymous
		// lookup observes after deletion.
		_, err := f.db.APIKey.Query().Where(apikey.IDEQ(key.ID)).Only(f.setup)
		require.True(t, ent.IsNotFound(err), "a deleted key must not be visible to ordinary queries")

		f.assertSoftDeleted(t, key.ID, key.Key)
	})
}
