// 职责: 验证 reasoning levels 复用模型缓存时的变更、事务、权限及返回值契约。
// 关联文件:
//
//	internal/server/biz/model.go
//	internal/server/biz/model_cache.go
//	internal/server/orchestrator/auto_reasoning_effort.go
//
// 注意事项: 直接 Ent 更新模拟备份恢复；不得将未提交的数据或可变切片放进共享缓存。
package biz

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/intercept"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/scopes"
)

func setupTestModelService(t *testing.T, cacheConfig xcache.Config) (*ModelService, *ent.Client, context.Context) {
	t.Helper()
	client := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=0")
	t.Cleanup(func() { client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	cache := NewModelCacheService(ModelCacheServiceParams{Ent: client, CacheConfig: cacheConfig})
	// Local hooks invalidate synchronously; stop self notifications and periodic
	// SQL to keep transaction and query-count assertions deterministic.
	cache.cache.Stop()
	t.Cleanup(cache.Stop)
	return NewModelService(ModelServiceParams{Ent: client, ModelCache: cache}), client, ctx
}

func createReasoningEffortModel(t *testing.T, client *ent.Client, ctx context.Context, modelID string, efforts []string, status model.Status) *ent.Model {
	t.Helper()
	return client.Model.Create().
		SetModelID(modelID).
		SetName(modelID).
		SetDeveloper("test").
		SetIcon("test").
		SetGroup("test").
		SetSettings(&objects.ModelSettings{}).
		SetModelCard(&objects.ModelCard{ReasoningEfforts: efforts}).
		SetStatus(status).
		SaveX(ctx)
}

// Warm the canonical entity path as routing/pricing do, so later assertions
// actually detect a missing invalidation rather than merely querying a cold ID.
func warmReasoningModel(t *testing.T, svc *ModelService, ctx context.Context, id string) {
	t.Helper()
	_, err := svc.GetModelByModelID(ctx, id, model.StatusEnabled)
	require.NoError(t, err)
}

func TestModelService_GetModelReasoningEfforts(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	createReasoningEffortModel(t, client, ctx, "known", []string{"low", "high"}, model.StatusEnabled)
	createReasoningEffortModel(t, client, ctx, "unknown", nil, model.StatusEnabled)
	createReasoningEffortModel(t, client, ctx, "empty-levels", []string{}, model.StatusEnabled)
	noCard := createReasoningEffortModel(t, client, ctx, "no-card", nil, model.StatusEnabled)
	client.Model.UpdateOneID(noCard.ID).SetModelCard(nil).SaveX(ctx)
	createReasoningEffortModel(t, client, ctx, "disabled", []string{"low"}, model.StatusDisabled)
	createReasoningEffortModel(t, client, ctx, "archived", []string{"low"}, model.StatusArchived)

	efforts, err := svc.GetModelReasoningEfforts(ctx, "known", "known", "unknown", "empty-levels", "no-card", "disabled", "archived", "missing", "", "")
	require.NoError(t, err)
	require.Len(t, efforts, 4)
	assert.Equal(t, []string{"low", "high"}, efforts["known"])
	for _, id := range []string{"unknown", "empty-levels", "no-card"} {
		value, ok := efforts[id]
		assert.True(t, ok, "present models without levels must be included")
		assert.Nil(t, value)
	}
	empty, err := svc.GetModelReasoningEfforts(ctx, "", "")
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestModelService_GetModelReasoningEfforts_SharedCacheAndCopies(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	createReasoningEffortModel(t, client, ctx, "model", []string{"low", "high"}, model.StatusEnabled)
	warmReasoningModel(t, svc, ctx, "model")
	svc.modelCache.cache.Stop() // Stop background SQL; retain mutation hooks.
	client.Model.Intercept(intercept.Func(func(context.Context, intercept.Query) error {
		return errors.New("unexpected Model SQL")
	}))
	first, err := svc.GetModelReasoningEfforts(ctx, "model")
	require.NoError(t, err)
	first["model"][0] = "caller-mutated"
	delete(first, "model")
	second, err := svc.GetModelReasoningEfforts(ctx, "model")
	require.NoError(t, err)
	require.Equal(t, []string{"low", "high"}, second["model"])
	entity, err := svc.GetModelByModelID(ctx, "model", model.StatusEnabled)
	require.NoError(t, err)
	require.Equal(t, []string{"low", "high"}, entity.ModelCard.ReasoningEfforts)
}

// Replaces the old private-cache test which required stale data after a direct
// update. Direct Ent writes (including backup restoration) now share the hook.
func TestModelService_GetModelReasoningEfforts_DirectAndBulkUpdates(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	rows := []*ent.Model{
		createReasoningEffortModel(t, client, ctx, "first", []string{"low"}, model.StatusEnabled),
		createReasoningEffortModel(t, client, ctx, "second", []string{"low"}, model.StatusEnabled),
	}
	for _, row := range rows {
		warmReasoningModel(t, svc, ctx, row.ModelID)
	}
	client.Model.UpdateOneID(rows[0].ID).SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"high"}}).SaveX(ctx)
	efforts, err := svc.GetModelReasoningEfforts(ctx, "first", "second")
	require.NoError(t, err)
	require.Equal(t, []string{"high"}, efforts["first"])
	require.Equal(t, []string{"low"}, efforts["second"])
	warmReasoningModel(t, svc, ctx, "first")
	_, err = client.Model.Update().Where(model.IDIn(rows[0].ID, rows[1].ID)).
		SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"minimal"}}).Save(ctx)
	require.NoError(t, err)
	efforts, err = svc.GetModelReasoningEfforts(ctx, "first", "second")
	require.NoError(t, err)
	for _, id := range []string{"first", "second"} {
		require.Equal(t, []string{"minimal"}, efforts[id])
	}
	_, err = svc.UpdateModel(ctx, rows[0].ID, &ent.UpdateModelInput{ModelCard: &objects.ModelCard{ReasoningEfforts: []string{"none"}}})
	require.NoError(t, err)
	efforts, err = svc.GetModelReasoningEfforts(ctx, "first")
	require.NoError(t, err)
	require.Equal(t, []string{"none"}, efforts["first"])
}

func TestModelService_GetModelReasoningEfforts_Invalidation(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	_, err := svc.GetModelByModelID(ctx, "new", model.StatusEnabled)
	require.True(t, ent.IsNotFound(err))
	efforts, err := svc.GetModelReasoningEfforts(ctx, "new")
	require.NoError(t, err)
	require.NotContains(t, efforts, "new")
	created, err := svc.CreateModel(ctx, ent.CreateModelInput{
		ModelID: "new", Name: "new", Developer: "test", Icon: "test", Group: "test",
		ModelCard: &objects.ModelCard{ReasoningEfforts: []string{"low"}}, Settings: &objects.ModelSettings{},
	})
	require.NoError(t, err)
	efforts, err = svc.GetModelReasoningEfforts(ctx, "new")
	require.NoError(t, err)
	require.NotContains(t, efforts, "new", "new models are disabled by default")
	_, err = svc.UpdateModelStatus(ctx, created.ID, model.StatusEnabled)
	require.NoError(t, err)
	warmReasoningModel(t, svc, ctx, "new")
	renamed := "renamed"
	_, err = svc.UpdateModel(ctx, created.ID, &ent.UpdateModelInput{ModelID: &renamed})
	require.NoError(t, err)
	efforts, err = svc.GetModelReasoningEfforts(ctx, "new", renamed)
	require.NoError(t, err)
	require.NotContains(t, efforts, "new")
	require.Equal(t, []string{"low"}, efforts[renamed])

	for _, change := range []struct {
		mutate func(context.Context, []int) error
		want   bool
	}{
		{svc.BulkDisableModels, false}, {svc.BulkEnableModels, true},
		{svc.BulkArchiveModels, false}, {svc.BulkEnableModels, true}, {svc.BulkDeleteModels, false},
	} {
		if !change.want {
			warmReasoningModel(t, svc, ctx, renamed)
		}
		require.NoError(t, change.mutate(ctx, []int{created.ID}))
		efforts, err = svc.GetModelReasoningEfforts(ctx, renamed)
		require.NoError(t, err)
		_, present := efforts[renamed]
		require.Equal(t, change.want, present)
		if present {
			require.Equal(t, []string{"low"}, efforts[renamed])
		}
	}
	// Direct creation must invalidate a previously missing canonical entry too.
	_, err = svc.GetModelByModelID(ctx, "direct", model.StatusEnabled)
	require.True(t, ent.IsNotFound(err))
	direct := createReasoningEffortModel(t, client, ctx, "direct", []string{"high"}, model.StatusEnabled)
	efforts, err = svc.GetModelReasoningEfforts(ctx, "direct")
	require.NoError(t, err)
	require.Equal(t, []string{"high"}, efforts["direct"])
	warmReasoningModel(t, svc, ctx, "direct")
	require.NoError(t, svc.DeleteModel(ctx, direct.ID))
	efforts, err = svc.GetModelReasoningEfforts(ctx, "direct")
	require.NoError(t, err)
	require.NotContains(t, efforts, "direct")

	// Bulk creation must also clear a pre-existing miss through the same hook.
	_, err = svc.GetModelByModelID(ctx, "bulk", model.StatusEnabled)
	require.True(t, ent.IsNotFound(err))
	bulk, err := svc.BulkCreateModels(ctx, []*ent.CreateModelInput{{
		ModelID: "bulk", Name: "bulk", Developer: "test", Icon: "test", Group: "test",
		ModelCard: &objects.ModelCard{ReasoningEfforts: []string{"high"}}, Settings: &objects.ModelSettings{},
	}})
	require.NoError(t, err)
	require.Len(t, bulk, 1)
	require.NoError(t, svc.BulkEnableModels(ctx, []int{bulk[0].ID}))
	efforts, err = svc.GetModelReasoningEfforts(ctx, "bulk")
	require.NoError(t, err)
	require.Equal(t, []string{"high"}, efforts["bulk"])
}

func TestModelService_GetModelReasoningEfforts_Transactions(t *testing.T) {
	for _, withTxContext := range []bool{false, true} {
		for _, commit := range []bool{false, true} {
			name := "client-only"
			if withTxContext {
				name = "tx-context"
			}
			if commit {
				name += "-commit"
			} else {
				name += "-rollback"
			}
			t.Run(name, func(t *testing.T) {
				svc, client, ctx := setupTestModelService(t, xcache.Config{})
				row := createReasoningEffortModel(t, client, ctx, "model", []string{"low"}, model.StatusEnabled)
				warmReasoningModel(t, svc, ctx, "model")
				tx, err := client.Tx(ctx)
				require.NoError(t, err)
				defer tx.Rollback()
				txCtx := ent.NewContext(ctx, tx.Client())
				if withTxContext {
					txCtx = ent.NewTxContext(txCtx, tx)
				}
				tx.Client().Model.UpdateOneID(row.ID).SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"high"}}).SaveX(txCtx)
				local, err := svc.GetModelReasoningEfforts(txCtx, "model")
				require.NoError(t, err)
				require.Equal(t, []string{"high"}, local["model"])
				shared, err := svc.GetModelReasoningEfforts(ctx, "model")
				require.NoError(t, err)
				require.Equal(t, []string{"low"}, shared["model"], "uncommitted data must not replace the cache")
				if commit {
					require.NoError(t, tx.Commit())
				} else {
					require.NoError(t, tx.Rollback())
				}
				after, err := svc.GetModelReasoningEfforts(ctx, "model")
				require.NoError(t, err)
				want := "low"
				if commit {
					want = "high"
				}
				require.Equal(t, []string{want}, after["model"])
			})
		}
	}
}

func TestModelService_GetModelReasoningEfforts_DifferentClient(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	createReasoningEffortModel(t, client, ctx, "model", []string{"low"}, model.StatusEnabled)
	warmReasoningModel(t, svc, ctx, "model")
	other := enttest.NewEntClient(t, "sqlite3", "file:reasoning-other?mode=memory&cache=shared&_fk=0")
	defer other.Close()
	otherCtx := ent.NewContext(ctx, other)
	createReasoningEffortModel(t, other, otherCtx, "model", []string{"high"}, model.StatusEnabled)
	efforts, err := svc.GetModelReasoningEfforts(otherCtx, "model")
	require.NoError(t, err)
	require.Equal(t, []string{"high"}, efforts["model"])
	efforts, err = svc.GetModelReasoningEfforts(ctx, "model")
	require.NoError(t, err)
	require.Equal(t, []string{"low"}, efforts["model"])
}

func TestModelService_GetModelReasoningEfforts_Privacy(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	createReasoningEffortModel(t, client, ctx, "model", []string{"low"}, model.StatusEnabled)
	owner := &ent.User{ID: 1, IsOwner: true}
	parent := contexts.WithUser(authz.NewUserContext(ent.NewContext(context.Background(), client), owner.ID), owner)
	allowed, err := authz.DelegatePlugin(parent, 1, []string{string(scopes.ScopeReadChannels)})
	require.NoError(t, err)
	denied, err := authz.DelegatePlugin(parent, 2, nil)
	require.NoError(t, err)
	for _, hot := range []bool{false, true} {
		if hot {
			warmReasoningModel(t, svc, ctx, "model")
		}
		for _, rejected := range []context.Context{context.Background(), denied} {
			result, err := svc.GetModelReasoningEfforts(rejected, "model")
			require.Error(t, err)
			require.Nil(t, result)
		}
		result, err := svc.GetModelReasoningEfforts(allowed, "model")
		require.NoError(t, err)
		require.Equal(t, []string{"low"}, result["model"])
	}
}

func TestModelService_GetModelReasoningEfforts_WatcherInvalidation(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	row := createReasoningEffortModel(t, client, ctx, "model", []string{"low"}, model.StatusEnabled)
	reader := &ModelCacheService{db: client, notifier: svc.modelCache.notifier}
	reader.initCache(reader.options(time.Minute))
	defer reader.Stop()
	require.NoError(t, reader.cache.Load(ctx))
	remote := NewModelService(ModelServiceParams{Ent: client, ModelCache: reader})
	efforts, err := remote.GetModelReasoningEfforts(ctx, "model")
	require.NoError(t, err)
	require.Equal(t, []string{"low"}, efforts["model"])
	client.Model.UpdateOneID(row.ID).SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"high"}}).SaveX(ctx)
	require.Eventually(t, func() bool {
		efforts, err := remote.GetModelReasoningEfforts(ctx, "model")
		return err == nil && len(efforts["model"]) == 1 && efforts["model"][0] == "high"
	}, time.Second, time.Millisecond)
}
