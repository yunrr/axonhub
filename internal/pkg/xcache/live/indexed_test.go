package live

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/pkg/watcher"
)

type testItem struct {
	Key       string
	Value     string
	UpdatedAt time.Time
	Deleted   bool
}

func newIndexedBatchTestCache(t *testing.T, loader func(context.Context, []string) ([]*testItem, error)) *IndexedCache[string, *testItem] {
	t.Helper()
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name: t.Name(), TTL: time.Minute,
		KeyFunc:      func(item *testItem) string { return item.Key },
		DeletedFunc:  func(item *testItem) bool { return item.Deleted },
		LoadManyFunc: loader,
		LoadOneFunc: func(_ context.Context, key string) (*testItem, error) {
			if key == "missing" {
				return nil, ErrKeyNotFound
			}
			return &testItem{Key: key, Value: "single"}, nil
		},
		RefreshInterval: time.Hour,
		LoadSinceFunc: func(context.Context, time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Time{}, nil
		},
	})
	cache.Stop() // No background refresh while asserting load counts/epochs.
	t.Cleanup(cache.Stop)
	return cache
}

type indexedBatchReadResult struct {
	items map[string]*testItem
	err   error
}

func startIndexedBatchRead(t *testing.T, cache *IndexedCache[string, *testItem], keys ...string) <-chan indexedBatchReadResult {
	t.Helper()
	return startIndexedCacheRead(t, cache, true, keys...)
}

func startIndexedCacheRead(t *testing.T, cache *IndexedCache[string, *testItem], batch bool, keys ...string) <-chan indexedBatchReadResult {
	t.Helper()
	result := make(chan indexedBatchReadResult, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Errorf("batch read panicked: %v", recovered)
				result <- indexedBatchReadResult{err: fmt.Errorf("batch read panic: %v", recovered)}
			}
		}()
		if batch {
			items, err := cache.GetMany(context.Background(), keys)
			result <- indexedBatchReadResult{items: items, err: err}
		} else {
			item, err := cache.Get(context.Background(), keys[0])
			result <- indexedBatchReadResult{items: map[string]*testItem{keys[0]: item}, err: err}
		}
	}()
	return result
}

func awaitIndexedBatchRead(t *testing.T, result <-chan indexedBatchReadResult) indexedBatchReadResult {
	t.Helper()
	select {
	case read := <-result:
		return read
	case <-time.After(2 * time.Second):
		t.Fatal("batch read did not complete")
		return indexedBatchReadResult{}
	}
}

func TestIndexedCache_GetManyCachesPositiveAndNegative(t *testing.T) {
	var loads int
	cache := newIndexedBatchTestCache(t, func(_ context.Context, keys []string) ([]*testItem, error) {
		loads++
		require.ElementsMatch(t, []string{"a", "missing", "deleted"}, keys)
		return []*testItem{{Key: "a", Value: "batch"}, {Key: "deleted", Deleted: true}, {Key: "unrequested"}}, nil
	})
	first, err := cache.GetMany(context.Background(), []string{"a", "missing", "a", "deleted"})
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, "batch", first["a"].Value)
	delete(first, "a")
	first["caller"] = &testItem{Key: "caller"}
	second, err := cache.GetMany(context.Background(), []string{"missing", "deleted", "a", "a"})
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, "batch", second["a"].Value)
	require.Equal(t, 1, loads)
	_, found := cache.GetCached("unrequested")
	require.False(t, found)
	empty, err := cache.GetMany(context.Background(), nil)
	require.NoError(t, err)
	require.Empty(t, empty)
	require.Equal(t, 1, loads)
}

func TestIndexedCache_GetManySingleKeyInteroperability(t *testing.T) {
	var singleLoads, batchLoads int
	cache := newIndexedBatchTestCache(t, func(_ context.Context, keys []string) ([]*testItem, error) {
		batchLoads++
		items := make([]*testItem, 0, len(keys))
		for _, key := range keys {
			if key != "batch-missing" {
				items = append(items, &testItem{Key: key, Value: "batch"})
			}
		}
		return items, nil
	})
	cache.opts.LoadOneFunc = func(_ context.Context, key string) (*testItem, error) {
		singleLoads++
		if key == "single-missing" {
			return nil, ErrKeyNotFound
		}
		return &testItem{Key: key, Value: "single"}, nil
	}
	_, err := cache.Get(context.Background(), "single-present")
	require.NoError(t, err)
	_, err = cache.Get(context.Background(), "single-missing")
	require.ErrorIs(t, err, ErrKeyNotFound)
	items, err := cache.GetMany(context.Background(), []string{"single-present", "single-missing"})
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Zero(t, batchLoads)
	_, err = cache.GetMany(context.Background(), []string{"batch-present", "batch-missing"})
	require.NoError(t, err)
	item, err := cache.Get(context.Background(), "batch-present")
	require.NoError(t, err)
	require.Equal(t, "batch", item.Value)
	_, err = cache.Get(context.Background(), "batch-missing")
	require.ErrorIs(t, err, ErrKeyNotFound)
	require.Equal(t, 2, singleLoads)
	require.Equal(t, 1, batchLoads)
}

func TestIndexedCache_GetManyDoubleChecksWithinFlight(t *testing.T) {
	cache := newIndexedBatchTestCache(t, func(context.Context, []string) ([]*testItem, error) {
		t.Error("already cached values must not reach the batch loader")
		return nil, errors.New("unexpected load")
	})
	// Snapshot the misses, then fill them via another reader before the flight
	// callback begins. Exercise the exact callback used by GetMany's sf.Do.
	_, cold, _ := cache.cachedMany([]string{"a", "missing"})
	require.Len(t, cold, 2)
	_, err := cache.Get(context.Background(), "a")
	require.NoError(t, err)
	_, err = cache.Get(context.Background(), "missing")
	require.ErrorIs(t, err, ErrKeyNotFound)
	items, err := cache.loadMany(context.Background(), cold)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "single", items["a"].Value)
}

func TestIndexedCache_GetManyTTLAndNegativeExpiration(t *testing.T) {
	var loads int
	cache := newIndexedBatchTestCache(t, func(_ context.Context, keys []string) ([]*testItem, error) {
		loads++
		if loads == 1 {
			return []*testItem{{Key: "present", Value: "first"}}, nil
		}
		require.ElementsMatch(t, []string{"present", "missing"}, keys)
		return []*testItem{{Key: "present", Value: "updated"}, {Key: "missing", Value: "created"}}, nil
	})
	_, err := cache.GetMany(context.Background(), []string{"present", "missing"})
	require.NoError(t, err)
	cache.mu.Lock()
	positiveExpiry := cache.index["present"].expireAt
	negativeExpiry := cache.index["missing"].expireAt
	// Expire only the fixture entries, without a new clock/TTL configuration.
	cache.index["present"].expireAt = time.Now().Add(-time.Second)
	cache.index["missing"].expireAt = time.Now().Add(-time.Second)
	cache.mu.Unlock()
	require.WithinDuration(t, time.Now().Add(time.Minute), positiveExpiry, time.Second)
	require.WithinDuration(t, time.Now().Add(5*time.Second), negativeExpiry, time.Second)
	items, err := cache.GetMany(context.Background(), []string{"present", "missing"})
	require.NoError(t, err)
	require.Equal(t, "updated", items["present"].Value)
	require.Equal(t, "created", items["missing"].Value)
	_, err = cache.GetMany(context.Background(), []string{"present", "missing"})
	require.NoError(t, err)
	require.Equal(t, 2, loads)
}

func TestIndexedCache_GetManyLoadErrorRecovery(t *testing.T) {
	failure := errors.New("batch unavailable")
	fail := true
	loads := 0
	cache := newIndexedBatchTestCache(t, func(context.Context, []string) ([]*testItem, error) {
		loads++
		if fail {
			return []*testItem{{Key: "cold"}}, failure
		}
		return []*testItem{{Key: "cold", Value: "recovered"}}, nil
	})
	cache.Set("hot", &testItem{Key: "hot"})
	items, err := cache.GetMany(context.Background(), []string{"hot", "cold", "missing"})
	require.ErrorIs(t, err, failure)
	require.Nil(t, items)
	cache.mu.RLock()
	_, coldStored := cache.index["cold"]
	_, missingStored := cache.index["missing"]
	cache.mu.RUnlock()
	require.False(t, coldStored)
	require.False(t, missingStored, "failed queries must not become negative entries")
	fail = false
	items, err = cache.GetMany(context.Background(), []string{"hot", "cold", "missing"})
	require.NoError(t, err)
	require.Equal(t, "recovered", items["cold"].Value)
	_, err = cache.GetMany(context.Background(), []string{"hot", "cold", "missing"})
	require.NoError(t, err)
	require.Equal(t, 2, loads)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	items, err = cache.GetMany(ctx, []string{"hot"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, items)
	loadCtx, cancelLoad := context.WithCancel(context.Background())
	cache.opts.LoadManyFunc = func(context.Context, []string) ([]*testItem, error) {
		cancelLoad()
		return []*testItem{{Key: "canceled-cold"}}, nil
	}
	items, err = cache.GetMany(loadCtx, []string{"canceled-cold", "canceled-missing"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, items)
	cache.mu.RLock()
	_, canceledPositive := cache.index["canceled-cold"]
	_, canceledNegative := cache.index["canceled-missing"]
	cache.mu.RUnlock()
	require.False(t, canceledPositive)
	require.False(t, canceledNegative)
	cache.opts.LoadManyFunc = nil
	_, err = cache.GetMany(context.Background(), []string{"hot"})
	require.ErrorContains(t, err, "LoadManyFunc is required")
	_, err = cache.Get(context.Background(), "hot")
	require.NoError(t, err, "existing single-key callers must remain compatible")
}

func TestIndexedCache_GetManyConcurrentSameBatch(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var loads atomic.Int32
	cache := newIndexedBatchTestCache(t, func(context.Context, []string) ([]*testItem, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		<-release
		return []*testItem{{Key: "a"}}, nil
	})
	first := startIndexedBatchRead(t, cache, "a", "missing")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("loader did not start")
	}
	followers := make([]<-chan indexedBatchReadResult, 8)
	for i := range followers {
		followers[i] = startIndexedBatchRead(t, cache, "missing", "a", "a")
	}
	unblock()
	read := awaitIndexedBatchRead(t, first)
	require.NoError(t, read.err)
	delete(read.items, "a")
	for _, result := range followers {
		read := awaitIndexedBatchRead(t, result)
		require.NoError(t, read.err)
		require.Contains(t, read.items, "a", "maps from coalesced reads must be independent")
		delete(read.items, "a")
	}
	require.EqualValues(t, 1, loads.Load())
	// Canonical flight identity includes epochs, ignores order and duplicates.
	_, keys, epochs := cache.cachedMany([]string{"new-a", "new-b"})
	before := cache.manyFlightKey(keys, epochs)
	_, reordered, sameEpochs := cache.cachedMany([]string{"new-b", "new-a", "new-a"})
	require.Equal(t, before, cache.manyFlightKey(reordered, sameEpochs))
	cache.Invalidate("new-a")
	_, keys, epochs = cache.cachedMany(keys)
	require.NotEqual(t, before, cache.manyFlightKey(keys, epochs))
}

func TestIndexedCache_GetManyInvalidationDoesNotRepublish(t *testing.T) {
	for _, negative := range []bool{false, true} {
		t.Run(fmt.Sprintf("negative=%t", negative), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var loads atomic.Int32
			cache := newIndexedBatchTestCache(t, func(context.Context, []string) ([]*testItem, error) {
				if loads.Add(1) == 1 {
					close(started)
					<-release
					if negative {
						return nil, nil
					}
					return []*testItem{{Key: "k", Value: "stale"}}, nil
				}
				return []*testItem{{Key: "k", Value: "fresh"}}, nil
			})
			old := startIndexedBatchRead(t, cache, "k")
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("loader did not start")
			}
			cache.Invalidate("k")
			// Must finish before the stale batch is unblocked: epoch changes
			// must detach new readers, not just prevent publication afterward.
			fresh := awaitIndexedBatchRead(t, startIndexedBatchRead(t, cache, "k"))
			require.NoError(t, fresh.err)
			require.Equal(t, "fresh", fresh.items["k"].Value)
			unblock()
			stale := awaitIndexedBatchRead(t, old)
			require.NoError(t, stale.err)
			item, err := cache.Get(context.Background(), "k")
			require.NoError(t, err)
			require.Equal(t, "fresh", item.Value)
			require.EqualValues(t, 2, loads.Load())
		})
	}
}

func TestIndexedCache_GetManyInvalidationAcrossSingleAndBatch(t *testing.T) {
	for _, batchFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch-first=%t", batchFirst), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var loads atomic.Int32
			loader := func() (*testItem, error) {
				if loads.Add(1) == 1 {
					close(started)
					<-release
					return &testItem{Key: "k", Value: "stale"}, nil
				}
				return &testItem{Key: "k", Value: "fresh"}, nil
			}
			cache := newIndexedBatchTestCache(t, func(context.Context, []string) ([]*testItem, error) {
				item, err := loader()
				return []*testItem{item}, err
			})
			cache.opts.LoadOneFunc = func(context.Context, string) (*testItem, error) { return loader() }
			// Actual Get and GetMany calls, in both directions, must share epochs.
			old := startIndexedCacheRead(t, cache, batchFirst, "k")
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("loader did not start")
			}
			cache.Invalidate("k")
			if batchFirst {
				item, err := cache.Get(context.Background(), "k")
				require.NoError(t, err)
				require.Equal(t, "fresh", item.Value)
			} else {
				fresh := awaitIndexedBatchRead(t, startIndexedBatchRead(t, cache, "k"))
				require.NoError(t, fresh.err)
				require.Equal(t, "fresh", fresh.items["k"].Value)
			}
			unblock()
			require.NoError(t, awaitIndexedBatchRead(t, old).err)
			item, ok := cache.GetCached("k")
			require.True(t, ok)
			require.Equal(t, "fresh", item.Value)
		})
	}
}

func TestIndexedCache_GetWithAutoLoad(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_autoload",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			atomic.AddInt32(&loadCount, 1)

			if key == "notfound" {
				return nil, ErrKeyNotFound
			}

			return &testItem{Key: key, Value: "loaded-" + key}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Get triggers auto-load
	v, err := cache.Get(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "loaded-key1", v.Value)
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))

	// Second get should hit cache
	v, err = cache.Get(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "loaded-key1", v.Value)
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount)) // no additional load

	// Not found case - should cache negative result
	_, err = cache.Get(context.Background(), "notfound")
	assert.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, int32(2), atomic.LoadInt32(&loadCount))

	// Second not found should hit negative cache, no additional load
	_, err = cache.Get(context.Background(), "notfound")
	assert.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, int32(2), atomic.LoadInt32(&loadCount)) // no additional load due to negative caching
}

func TestIndexedCache_GetCached(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_getcached",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// GetCached should not trigger load
	_, ok := cache.GetCached("key1")
	assert.False(t, ok)

	// After Get, GetCached should work
	cache.Get(context.Background(), "key1")
	v, ok := cache.GetCached("key1")
	assert.True(t, ok)
	assert.Equal(t, "loaded", v.Value)
}

func TestIndexedCache_Invalidate(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_invalidate",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			count := atomic.AddInt32(&loadCount, 1)
			return &testItem{Key: key, Value: "v" + string('0'+count)}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Initial load
	v, _ := cache.Get(context.Background(), "key1")
	assert.Equal(t, "v1", v.Value)

	// Invalidate
	cache.Invalidate("key1")

	// Should not be in cache
	_, ok := cache.GetCached("key1")
	assert.False(t, ok)

	// Next Get triggers reload
	v, _ = cache.Get(context.Background(), "key1")
	assert.Equal(t, "v2", v.Value)
	assert.Equal(t, int32(2), atomic.LoadInt32(&loadCount))
}

func TestIndexedCache_Reload(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_reload",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			count := atomic.AddInt32(&loadCount, 1)
			return &testItem{Key: key, Value: "v" + string('0'+count)}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Initial load
	v, _ := cache.Get(context.Background(), "key1")
	assert.Equal(t, "v1", v.Value)

	// Reload forces fresh load
	v, err := cache.Reload(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "v2", v.Value)
	assert.Equal(t, int32(2), atomic.LoadInt32(&loadCount))
}

func TestIndexedCache_Set(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_set",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Manual set
	cache.Set("key1", &testItem{Key: "key1", Value: "manual"})

	v, ok := cache.GetCached("key1")
	assert.True(t, ok)
	assert.Equal(t, "manual", v.Value)
}

func TestIndexedCache_SingleFlight(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_singleflight",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			atomic.AddInt32(&loadCount, 1)
			time.Sleep(100 * time.Millisecond) // Simulate slow load

			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Concurrent loads for same key
	done := make(chan bool)

	for range 5 {
		go func() {
			cache.Get(context.Background(), "key1")

			done <- true
		}()
	}

	for range 5 {
		<-done
	}

	// Should only load once due to singleflight
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))
}

func TestIndexedCache_Load(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_load",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return []*testItem{
				{Key: "key1", Value: "v1"},
				{Key: "key2", Value: "v2"},
			}, time.Now(), nil
		},
	})
	defer cache.Stop()

	err := cache.Load(context.Background())
	require.NoError(t, err)

	assert.Equal(t, 2, cache.Len())

	v, ok := cache.GetCached("key1")
	assert.True(t, ok)
	assert.Equal(t, "v1", v.Value)
}

func TestIndexedCache_IncrementalRefresh(t *testing.T) {
	var loadCount int32

	baseTime := time.Now()

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_incremental",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: 50 * time.Millisecond,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			count := atomic.AddInt32(&loadCount, 1)
			if count == 1 {
				return []*testItem{
					{Key: "key1", Value: "v1"},
				}, baseTime, nil
			}
			// Incremental update
			return []*testItem{
				{Key: "key1", Value: "v1-updated"},
				{Key: "key2", Value: "v2"},
			}, baseTime.Add(time.Second), nil
		},
	})
	defer cache.Stop()

	// Initial load
	err := cache.Load(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, cache.Len())

	// Wait for periodic refresh
	time.Sleep(150 * time.Millisecond)

	// Should have incremental updates
	v, ok := cache.GetCached("key1")
	assert.True(t, ok)
	assert.Equal(t, "v1-updated", v.Value)

	_, ok = cache.GetCached("key2")
	assert.True(t, ok)
}

func TestIndexedCache_SoftDelete(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_softdelete",
		KeyFunc:         func(v *testItem) string { return v.Key },
		DeletedFunc:     func(v *testItem) bool { return v.Deleted },
		RefreshInterval: 50 * time.Millisecond,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			count := atomic.AddInt32(&loadCount, 1)
			if count == 1 {
				return []*testItem{
					{Key: "key1", Value: "v1"},
					{Key: "key2", Value: "v2"},
				}, time.Now(), nil
			}
			// Mark key1 as deleted
			return []*testItem{
				{Key: "key1", Deleted: true},
			}, time.Now(), nil
		},
	})
	defer cache.Stop()

	err := cache.Load(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, cache.Len())

	// Wait for incremental refresh with deletion
	time.Sleep(150 * time.Millisecond)

	assert.Equal(t, 1, cache.Len())
	_, ok := cache.GetCached("key1")
	assert.False(t, ok)
	_, ok = cache.GetCached("key2")
	assert.True(t, ok)
}

func TestIndexedCache_DeletedFuncOnLoadOne(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_deleted_loadone",
		KeyFunc:         func(v *testItem) string { return v.Key },
		DeletedFunc:     func(v *testItem) bool { return v.Deleted },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "v", Deleted: true}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// LoadOne returns deleted item, should not be cached
	_, err := cache.Get(context.Background(), "key1")
	assert.Error(t, err)
	assert.Equal(t, 0, cache.Len())
}

func TestIndexedCache_GetAll(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_getall",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	cache.Set("key1", &testItem{Key: "key1", Value: "v1"})
	cache.Set("key2", &testItem{Key: "key2", Value: "v2"})

	all := cache.GetAll()
	assert.Len(t, all, 2)
	assert.Equal(t, "v1", all["key1"].Value)
	assert.Equal(t, "v2", all["key2"].Value)
}

func TestIndexedCache_TTL(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_ttl",
		TTL:             100 * time.Millisecond,
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Set and verify
	cache.Set("key1", &testItem{Key: "key1", Value: "v1"})
	v, ok := cache.GetCached("key1")
	assert.True(t, ok)
	assert.Equal(t, "v1", v.Value)

	// Wait for expiration
	time.Sleep(150 * time.Millisecond)

	// Should be expired
	_, ok = cache.GetCached("key1")
	assert.False(t, ok)

	// Get should trigger reload
	v, err := cache.Get(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "loaded", v.Value)
}

func TestIndexedCache_TTLWithLoadOne(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_ttl_loadone",
		TTL:             100 * time.Millisecond,
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			atomic.AddInt32(&loadCount, 1)
			return &testItem{Key: key, Value: "loaded-" + key}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// First Get triggers load
	v, err := cache.Get(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "loaded-key1", v.Value)
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))

	// Second Get hits cache
	v, err = cache.Get(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "loaded-key1", v.Value)
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))

	// Wait for expiration
	time.Sleep(150 * time.Millisecond)

	// Get should trigger reload after expiration
	v, err = cache.Get(context.Background(), "key1")
	assert.NoError(t, err)
	assert.Equal(t, "loaded-key1", v.Value)
	assert.Equal(t, int32(2), atomic.LoadInt32(&loadCount))
}

func TestIndexedCache_WatcherTriggersIncrementalRefresh(t *testing.T) {
	var loadSinceCount int32

	w := watcher.NewMemoryWatcher[CacheEvent[string]](watcher.MemoryWatcherOptions{Buffer: 1})

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_watcher_indexed",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		DebounceDelay:   10 * time.Millisecond,
		Watcher:         w,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			count := atomic.AddInt32(&loadSinceCount, 1)
			if count == 1 {
				return []*testItem{{Key: "key1", Value: "v1"}}, time.Now(), nil
			}

			return []*testItem{{Key: "key1", Value: "v2"}}, time.Now(), nil
		},
	})
	defer cache.Stop()

	require.NoError(t, w.Notify(context.Background(), NewRefreshEvent[string](time.Now().Add(time.Second))))
	require.Eventually(t, func() bool {
		v, ok := cache.GetCached("key1")
		return ok && v.Value == "v1"
	}, time.Second, 10*time.Millisecond)

	require.NoError(t, w.Notify(context.Background(), NewRefreshEvent[string](time.Now().Add(2*time.Second))))
	require.Eventually(t, func() bool {
		v, ok := cache.GetCached("key1")
		return ok && v.Value == "v2"
	}, time.Second, 10*time.Millisecond)
}

func TestIndexedCache_WatcherInvalidateKeys(t *testing.T) {
	w := watcher.NewMemoryWatcher[CacheEvent[string]](watcher.MemoryWatcherOptions{Buffer: 1})

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_watcher_invalidate",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		DebounceDelay:   10 * time.Millisecond,
		Watcher:         w,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded-" + key}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	_, _ = cache.Get(context.Background(), "key1")
	_, ok := cache.GetCached("key1")
	require.True(t, ok)

	require.NoError(t, w.Notify(context.Background(), NewInvalidateKeysEvent("key1")))
	require.Eventually(t, func() bool {
		_, ok := cache.GetCached("key1")
		return !ok
	}, time.Second, 10*time.Millisecond)
}

func TestIndexedCache_WatcherReloadKeys(t *testing.T) {
	var loadCount int32

	w := watcher.NewMemoryWatcher[CacheEvent[string]](watcher.MemoryWatcherOptions{Buffer: 1})

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_watcher_reload",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		DebounceDelay:   10 * time.Millisecond,
		Watcher:         w,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			count := atomic.AddInt32(&loadCount, 1)
			return &testItem{Key: key, Value: fmt.Sprintf("v%d", count)}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	v, _ := cache.Get(context.Background(), "key1")
	require.Equal(t, "v1", v.Value)

	require.NoError(t, w.Notify(context.Background(), NewReloadKeysEvent("key1")))
	require.Eventually(t, func() bool {
		v, ok := cache.GetCached("key1")
		return ok && v.Value == "v2"
	}, time.Second, 10*time.Millisecond)
}

func TestIndexedCache_CleanupExpired(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_cleanup",
		TTL:             100 * time.Millisecond,
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Set items
	cache.Set("key1", &testItem{Key: "key1", Value: "v1"})
	cache.Set("key2", &testItem{Key: "key2", Value: "v2"})
	assert.Equal(t, 2, cache.Len())

	// Wait for expiration
	time.Sleep(150 * time.Millisecond)

	// Items should still be in map but expired
	assert.Equal(t, 0, cache.Len()) // Len excludes expired items

	// Cleanup expired
	cache.CleanupExpired()

	// Verify cleanup
	assert.Equal(t, 0, cache.Len())
}

func TestIndexedCache_NoTTL(t *testing.T) {
	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_no_ttl",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			return &testItem{Key: key, Value: "loaded"}, nil
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// Set without TTL
	cache.Set("key1", &testItem{Key: "key1", Value: "v1"})

	// Should not expire
	time.Sleep(50 * time.Millisecond)

	v, ok := cache.GetCached("key1")
	assert.True(t, ok)
	assert.Equal(t, "v1", v.Value)
}

func TestIndexedCache_LoadOneFuncRequired(t *testing.T) {
	// LoadOneFunc is required, should panic if not provided
	assert.Panics(t, func() {
		NewIndexedCache(IndexedOptions[string, *testItem]{
			Name:            "test_no_loadone",
			KeyFunc:         func(v *testItem) string { return v.Key },
			RefreshInterval: time.Hour,
			LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
				return nil, time.Now(), nil
			},
		})
	})
}

func TestIndexedCache_KeyFuncRequired(t *testing.T) {
	// KeyFunc is required, should panic if not provided
	assert.Panics(t, func() {
		NewIndexedCache(IndexedOptions[string, *testItem]{
			Name:            "test_no_keyfunc",
			RefreshInterval: time.Hour,
			LoadOneFunc:     func(ctx context.Context, key string) (*testItem, error) { return nil, nil },
			LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
				return nil, time.Now(), nil
			},
		})
	})
}

func TestIndexedCache_RefreshIntervalRequired(t *testing.T) {
	// RefreshInterval is required, should panic if not provided
	assert.Panics(t, func() {
		NewIndexedCache(IndexedOptions[string, *testItem]{
			Name:        "test_no_refreshinterval",
			KeyFunc:     func(v *testItem) string { return v.Key },
			LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) { return nil, nil },
			LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
				return nil, time.Now(), nil
			},
			RefreshInterval: 0,
		})
	})
}

func TestIndexedCache_LoadSinceFuncRequired(t *testing.T) {
	// LoadSinceFunc is required, should panic if not provided
	assert.Panics(t, func() {
		NewIndexedCache(IndexedOptions[string, *testItem]{
			Name:            "test_no_loadsince",
			KeyFunc:         func(v *testItem) string { return v.Key },
			LoadOneFunc:     func(ctx context.Context, key string) (*testItem, error) { return nil, nil },
			RefreshInterval: time.Hour,
		})
	})
}

func TestIndexedCache_NegativeCacheWithTTL(t *testing.T) {
	var loadCount int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_negative_ttl",
		TTL:             100 * time.Millisecond,
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(ctx context.Context, key string) (*testItem, error) {
			atomic.AddInt32(&loadCount, 1)
			return nil, ErrKeyNotFound
		},
		LoadSinceFunc: func(ctx context.Context, since time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	// First request - should load and cache negative result
	_, err := cache.Get(context.Background(), "notfound")
	assert.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))

	// Second request - should hit negative cache
	_, err = cache.Get(context.Background(), "notfound")
	assert.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, int32(1), atomic.LoadInt32(&loadCount))

	// Wait for negative TTL expiration
	time.Sleep(6 * time.Second)

	// Third request - should reload after expiration
	_, err = cache.Get(context.Background(), "notfound")
	assert.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, int32(2), atomic.LoadInt32(&loadCount))
}

func TestIndexedCache_InvalidateDuringLoadDoesNotRepublish(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_invalidate_during_load",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(context.Context, string) (*testItem, error) {
			if loads.Add(1) == 1 {
				close(started)
				<-release

				return nil, ErrKeyNotFound
			}

			return &testItem{Key: "k", Value: "created"}, nil
		},
		LoadSinceFunc: func(context.Context, time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := cache.Get(context.Background(), "k")
		assert.ErrorIs(t, err, ErrKeyNotFound)
	}()

	<-started
	cache.Invalidate("k")
	close(release)
	<-done

	_, found := cache.GetCached("k")
	require.False(t, found, "in-flight miss must not become a negative cache entry after invalidation")

	item, err := cache.Get(context.Background(), "k")
	require.NoError(t, err)
	require.Equal(t, "created", item.Value)
	require.Equal(t, int32(2), loads.Load())
}

func TestIndexedCache_InvalidateDuringRefreshDoesNotRepublish(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var refreshes atomic.Int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_invalidate_during_refresh",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(context.Context, string) (*testItem, error) {
			return nil, ErrKeyNotFound
		},
		LoadSinceFunc: func(context.Context, time.Time) ([]*testItem, time.Time, error) {
			if refreshes.Add(1) == 1 {
				return []*testItem{{Key: "k", Value: "current"}}, time.Now(), nil
			}

			close(started)
			<-release

			return []*testItem{{Key: "k", Value: "stale"}}, time.Now(), nil
		},
	})
	defer cache.Stop()

	require.NoError(t, cache.Load(context.Background()))
	item, found := cache.GetCached("k")
	require.True(t, found)
	require.Equal(t, "current", item.Value)

	done := make(chan error, 1)
	go func() {
		done <- cache.inner.Load(context.Background(), true)
	}()

	<-started
	cache.Invalidate("k")
	close(release)
	require.NoError(t, <-done)

	_, found = cache.GetCached("k")
	require.False(t, found, "refresh that started before invalidation must not restore the key")
}

func TestIndexedCache_GetAfterInvalidateDoesNotJoinInFlightLoad(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	var loads atomic.Int32

	cache := NewIndexedCache(IndexedOptions[string, *testItem]{
		Name:            "test_get_after_invalidate",
		KeyFunc:         func(v *testItem) string { return v.Key },
		RefreshInterval: time.Hour,
		LoadOneFunc: func(context.Context, string) (*testItem, error) {
			if loads.Add(1) == 1 {
				close(started)
				<-release

				return &testItem{Key: "k", Value: "stale"}, nil
			}

			return &testItem{Key: "k", Value: "fresh"}, nil
		},
		LoadSinceFunc: func(context.Context, time.Time) ([]*testItem, time.Time, error) {
			return nil, time.Now(), nil
		},
	})
	defer cache.Stop()

	done := make(chan struct{})
	go func() {
		defer close(done)

		_, _ = cache.Get(context.Background(), "k")
	}()

	<-started
	cache.Invalidate("k")

	// The first load is still blocked; a reader arriving now must not share it.
	item, err := cache.Get(context.Background(), "k")
	require.NoError(t, err)
	require.Equal(t, "fresh", item.Value)

	close(release)
	<-done

	item, found := cache.GetCached("k")
	require.True(t, found)
	require.Equal(t, "fresh", item.Value, "the stale in-flight load must not overwrite the fresh value")
	require.Equal(t, int32(2), loads.Load())
}
