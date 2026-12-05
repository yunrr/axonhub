// 职责: 验证 Model live cache 的查询次数、权限、事务和模型变更行为。
// 关联文件:
//
//	internal/server/biz/model_cache.go
//	internal/server/biz/model.go
//	internal/server/biz/channel_price.go

package biz

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/intercept"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
)

// Counts actual SELECT statements at the Ent SQL driver's logging boundary.
// SQL text and arguments are discarded; only the count is retained.
func TestModelCacheBatchColdMissOneSQL(t *testing.T) {
	var reads atomic.Int32
	client := enttest.Open(t, "sqlite3", "file:model-cache-batch?mode=memory&cache=shared&_fk=0",
		enttest.WithOptions(ent.Debug(), ent.Log(func(args ...any) {
			if len(args) > 0 {
				message, _ := args[0].(string)
				if strings.Contains(message, "query=SELECT") {
					reads.Add(1)
				}
			}
		})))
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ids := []string{"", "missing", "missing"}
	for i := range 24 {
		id := fmt.Sprintf("batch-%d", i)
		createReasoningEffortModel(t, client, ctx, id, []string{"low"}, model.StatusEnabled)
		ids = append(ids, id, id)
	}
	cache := NewModelCacheService(ModelCacheServiceParams{Ent: client})
	defer cache.Stop()
	cache.cache.Stop() // Keep hooks, disable background SQL and self notifications.
	svc := NewModelService(ModelServiceParams{Ent: client, ModelCache: cache})
	for _, id := range ids {
		cache.cache.Invalidate(id)
	}
	reads.Store(0)
	efforts, err := svc.GetModelReasoningEfforts(ctx, ids...)
	require.NoError(t, err)
	require.Len(t, efforts, 24)
	for _, levels := range efforts {
		require.Equal(t, []string{"low"}, levels)
	}
	require.EqualValues(t, 1, reads.Load(), "all cold misses must use exactly one SQL SELECT")

	// Repeating the exact full batch, including missing IDs, must be zero SQL.
	reads.Store(0)
	repeated, err := svc.GetModelReasoningEfforts(ctx, ids...)
	require.NoError(t, err)
	require.Equal(t, efforts, repeated)
	require.Zero(t, reads.Load(), "both positive and negative cold results must be cached")
	reordered := slices.Clone(ids)
	slices.Reverse(reordered)
	_, err = svc.GetModelReasoningEfforts(ctx, reordered...)
	require.NoError(t, err)
	require.Zero(t, reads.Load(), "reordering/duplicate IDs must not cause another query")

	// A mixed batch must query only the invalidated keys, once, then be hot again.
	cache.cache.Invalidate("batch-1")
	cache.cache.Invalidate("missing")
	_, err = svc.GetModelReasoningEfforts(ctx, ids...)
	require.NoError(t, err)
	require.EqualValues(t, 1, reads.Load())
	reads.Store(0)
	_, err = svc.GetModelReasoningEfforts(ctx, ids...)
	require.NoError(t, err)
	require.Zero(t, reads.Load())
	// Verify the real suffix shape with a hot base and absent complete name.
	_, err = svc.GetModelReasoningEfforts(ctx, "batch-0-high", "batch-0")
	require.NoError(t, err)
	require.EqualValues(t, 1, reads.Load())
	reads.Store(0)
	for range 3 {
		levels, err := svc.GetModelReasoningEfforts(ctx, "batch-0-high", "batch-0")
		require.NoError(t, err)
		require.NotContains(t, levels, "batch-0-high")
		require.Equal(t, []string{"low"}, levels["batch-0"])
	}
	require.Zero(t, reads.Load(), "hot base plus negative complete name must cost zero SQL")
	_, err = svc.GetModelReasoningEfforts(ctx, "", "")
	require.NoError(t, err)
	require.Zero(t, reads.Load(), "empty IDs must not trigger SQL")
}

func TestModelCacheBatchErrorsAndRecovery(t *testing.T) {
	svc, client, ctx := setupTestModelService(t, xcache.Config{})
	createReasoningEffortModel(t, client, ctx, "hot", []string{"low"}, model.StatusEnabled)
	createReasoningEffortModel(t, client, ctx, "cold", []string{"high"}, model.StatusEnabled)
	warmReasoningModel(t, svc, ctx, "hot")
	failure := errors.New("batch query failed")
	fail := true
	client.Model.Intercept(intercept.Func(func(context.Context, intercept.Query) error {
		if fail {
			return failure
		}
		return nil
	}))
	result, err := svc.GetModelReasoningEfforts(ctx, "hot", "cold")
	require.ErrorIs(t, err, failure)
	require.Nil(t, result, "a failed batch must not return a misleading partial result")
	fail = false
	result, err = svc.GetModelReasoningEfforts(ctx, "hot", "cold")
	require.NoError(t, err)
	require.Equal(t, []string{"high"}, result["cold"], "failed loads must not poison future reads")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	result, err = svc.GetModelReasoningEfforts(canceled, "hot")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}

func TestModelCacheReadsWithoutSQL(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:model-cache-reads?mode=memory&cache=shared&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	createModelLibraryPriceEntry(t, ctx, client, "model", model.StatusEnabled, objects.ModelCardCost{Input: 2})
	cache := NewModelCacheService(ModelCacheServiceParams{Ent: client})
	cache.Stop() // Disable background SQL while asserting hot-path query counts.
	// Warm negative entries; IndexedCache queries a missing key once, then caches it.
	for _, key := range []string{"absent", "model-high", "absent-high"} {
		_, err := cache.get(ctx, client, key)
		require.True(t, ent.IsNotFound(err))
	}
	client.Model.Intercept(intercept.Func(func(context.Context, intercept.Query) error {
		return errors.New("unexpected Model SQL")
	}))
	models := &ModelService{AbstractService: &AbstractService{db: client}, modelCache: cache}
	channels := &ChannelService{AbstractService: &AbstractService{db: client}, modelCache: cache}
	for range 3 {
		item, err := models.GetModelByModelID(ctx, "model", model.StatusEnabled)
		require.NoError(t, err)
		require.Equal(t, float64(2), item.ModelCard.Cost.Input)
		_, err = models.GetModelByModelID(ctx, "absent", model.StatusEnabled)
		require.True(t, ent.IsNotFound(err))
		_, err = models.GetModelByModelID(ctx, "model", model.StatusArchived)
		require.True(t, ent.IsNotFound(err))
		price, found := channels.resolveModelLibraryPrice(WithModelLibraryPriceMemo(ctx), "model-high")
		require.True(t, found)
		require.Equal(t, "2", price.Items[0].Pricing.UsagePerUnit.String())
		_, found = channels.resolveModelLibraryPrice(WithModelLibraryPriceMemo(ctx), "absent-high")
		require.False(t, found)
	}
	_, err := models.GetModelByModelID(context.Background(), "model", model.StatusEnabled)
	require.Error(t, err, "cache hits must not bypass Model authorization")
	_, err = models.ListModels(context.Background(), nil)
	require.Error(t, err)
	// A failed refresh must leave the last good snapshot available.
	require.Error(t, cache.cache.Load(ctx))
	_, err = models.GetModelByModelID(ctx, "model", model.StatusEnabled)
	require.NoError(t, err)
}

func TestModelCacheMutationsAndTransactions(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:model-cache-mutations?mode=memory&cache=shared&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	cache := NewModelCacheService(ModelCacheServiceParams{Ent: client})
	defer cache.Stop()
	createModelLibraryPriceEntry(t, ctx, client, "old", model.StatusEnabled, objects.ModelCardCost{Input: 2})
	item, err := cache.get(ctx, client, "old")
	require.NoError(t, err)

	_, err = cache.get(ctx, client, "new")
	require.True(t, ent.IsNotFound(err))
	var reads atomic.Int32
	client.Model.Intercept(intercept.Func(func(context.Context, intercept.Query) error {
		reads.Add(1)
		return nil
	}))
	_, err = client.Model.UpdateOneID(item.ID).SetName("unauthorized").Save(context.Background())
	require.Error(t, err)
	require.Zero(t, reads.Load(), "unauthorized mutation must not read cache invalidation keys")
	for _, commit := range []bool{false, true} {
		tx, err := client.Tx(ctx)
		require.NoError(t, err)
		// Deliberately omit ent.NewTxContext: the mutation hook must discover
		// the transaction from the mutation itself.
		txCtx := ent.NewContext(ctx, tx.Client())
		_, err = tx.Client().Model.UpdateOneID(item.ID).SetModelID("new").Save(txCtx)
		require.NoError(t, err)
		_, err = cache.get(txCtx, ent.FromContext(txCtx), "new")
		require.NoError(t, err, "transaction must read its own writes")
		_, err = cache.get(ctx, client, "new")
		require.True(t, ent.IsNotFound(err), "uncommitted data must not enter cache")
		if commit {
			require.NoError(t, tx.Commit())
		} else {
			require.NoError(t, tx.Rollback())
		}
	}
	_, err = cache.get(ctx, client, "old")
	require.True(t, ent.IsNotFound(err), "rename must remove the old key")
	_, err = cache.get(ctx, client, "new")
	require.NoError(t, err)
	_, err = client.Model.Update().Where(model.ID(item.ID)).SetStatus(model.StatusArchived).Save(ctx)
	require.NoError(t, err)
	channels := &ChannelService{AbstractService: &AbstractService{db: client}, modelCache: cache}
	_, found := channels.resolveModelLibraryPrice(ctx, "new")
	require.False(t, found, "archived models must not supply fallback prices")
	require.NoError(t, client.Model.DeleteOneID(item.ID).Exec(ctx))
	_, err = cache.get(ctx, client, "new")
	require.True(t, ent.IsNotFound(err), "soft-deleted model must disappear")
}

func TestModelCacheWatcherRefresh(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:model-cache-watcher?mode=memory&cache=shared&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	cache := NewModelCacheService(ModelCacheServiceParams{Ent: client})
	defer cache.Stop()
	// Independent reader with no local mutation hook, sharing the notification
	// stream exactly as a remote instance would through Redis.
	reader := &ModelCacheService{db: client, notifier: cache.notifier}
	reader.initCache(reader.options(time.Minute))
	defer reader.Stop()
	require.NoError(t, reader.cache.Load(ctx))
	_, err := reader.get(ctx, client, "added")
	require.True(t, ent.IsNotFound(err))

	createModelLibraryPriceEntry(t, ctx, client, "added", model.StatusDisabled, objects.ModelCardCost{Input: 3})
	require.Eventually(t, func() bool {
		_, err := reader.get(ctx, client, "added")
		return err == nil
	}, time.Second, time.Millisecond)
}

func TestModelCacheIncrementalRenameAndDelete(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:model-cache-incremental?mode=memory&cache=shared&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	createModelLibraryPriceEntry(t, ctx, client, "before", model.StatusEnabled, objects.ModelCardCost{Input: 1})
	// No mutation hook or watcher: periodic refresh must compensate for lost notifications.
	reader := &ModelCacheService{db: client}
	options := reader.options(time.Minute)
	options.RefreshInterval = 20 * time.Millisecond
	reader.initCache(options)
	defer reader.Stop()
	require.NoError(t, reader.cache.Load(ctx))
	item, err := reader.get(ctx, client, "before")
	require.NoError(t, err)
	_, err = client.Model.UpdateOneID(item.ID).SetModelID("after").Save(ctx)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, old := reader.cache.GetCached("before")
		updated, found := reader.cache.GetCached("after")
		return !old && found && updated.ID == item.ID
	}, time.Second, time.Millisecond)
	_, err = client.Model.UpdateOneID(item.ID).SetStatus(model.StatusArchived).Save(ctx)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		item, ok := reader.cache.GetCached("after")
		return ok && item.Status == model.StatusArchived
	}, time.Second, time.Millisecond)
	require.NoError(t, client.Model.DeleteOneID(item.ID).Exec(ctx))
	require.Eventually(t, func() bool {
		_, ok := reader.cache.GetCached("after")
		return !ok
	}, time.Second, time.Millisecond)
}

func TestModelCacheTTLAndLoadErrors(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:model-cache-ttl?mode=memory&cache=shared&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	createModelLibraryPriceEntry(t, ctx, client, "ttl", model.StatusEnabled, objects.ModelCardCost{Input: 1})
	reader := &ModelCacheService{db: client}
	reader.initCache(reader.options(20 * time.Millisecond))
	reader.Stop()
	require.NoError(t, reader.cache.Load(ctx))
	item, err := reader.get(ctx, client, "ttl")
	require.NoError(t, err)
	_, err = client.Model.UpdateOneID(item.ID).SetName("changed").Save(ctx)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		item, err := reader.get(ctx, client, "ttl")
		return err == nil && item.Name == "changed"
	}, time.Second, time.Millisecond)
	reader.cache.Invalidate("ttl")
	fail := true
	client.Model.Intercept(intercept.Func(func(context.Context, intercept.Query) error {
		if fail {
			return errors.New("transient query failure")
		}
		return nil
	}))
	_, err = reader.get(ctx, client, "ttl")
	require.Error(t, err)
	fail = false
	item, err = reader.get(ctx, client, "ttl")
	require.NoError(t, err, "a database error must not become a negative cache entry")
	require.Equal(t, "changed", item.Name)
}
