package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	builder "github.com/fantasticbin/QueryBuilder/v2"
	"github.com/fantasticbin/QueryBuilder/v2/core"
)

// --- mockCache 实现 CacheProvider ---

type mockCache struct{ store map[string][]byte }

func newMockCache() *mockCache { return &mockCache{store: map[string][]byte{}} }
func (m *mockCache) Get(_ context.Context, key string) ([]byte, bool) {
	v, ok := m.store[key]
	return v, ok
}
func (m *mockCache) Set(_ context.Context, key string, value []byte, _ time.Duration) {
	m.store[key] = value
}

// --- mockQuerier 实现 builder.Querier[R]，仅 GetQueryMeta() 返回可配置元信息 ---

type mockQuerier[R any] struct {
	meta core.QueryMeta
}

func (m *mockQuerier[R]) GetQueryMeta() core.QueryMeta { return m.meta }

// setter 桩（均返回自身，满足 Querier[R] 链式调用）
func (m *mockQuerier[R]) Use(_ builder.Middleware[R]) builder.Querier[R]                   { return m }
func (m *mockQuerier[R]) SetStart(_ uint32) builder.Querier[R]                             { return m }
func (m *mockQuerier[R]) SetLimit(_ uint32) builder.Querier[R]                             { return m }
func (m *mockQuerier[R]) SetNeedTotal(_ bool) builder.Querier[R]                           { return m }
func (m *mockQuerier[R]) SetTotalLimit(_ uint32) builder.Querier[R]                        { return m }
func (m *mockQuerier[R]) SetNeedPagination(_ bool) builder.Querier[R]                      { return m }
func (m *mockQuerier[R]) SetFields(_ ...string) builder.Querier[R]                         { return m }
func (m *mockQuerier[R]) SetBeforeQueryHook(_ builder.BeforeQueryHook) builder.Querier[R]  { return m }
func (m *mockQuerier[R]) SetAfterQueryHook(_ builder.AfterQueryHook[R]) builder.Querier[R] { return m }
func (m *mockQuerier[R]) SetCursorField(_ ...string) builder.Querier[R]                    { return m }
func (m *mockQuerier[R]) SetCursorValue(_ ...any) builder.Querier[R]                       { return m }

// 查询方法桩
func (m *mockQuerier[R]) QueryList(_ context.Context) (*core.ListResult[R], error) {
	return nil, nil
}
func (m *mockQuerier[R]) QueryCursor(_ context.Context) iter.Seq2[*R, error] { return nil }
func (m *mockQuerier[R]) QueryPage(_ context.Context) (*core.CursorPageResult[R], error) {
	return nil, nil
}
func (m *mockQuerier[R]) Explain(_ context.Context) (string, error) { return "", nil }

// --- 测试辅助 ---

func baseMeta() core.QueryMeta {
	return core.QueryMeta{DataSource: core.Gorm, Start: 0, Limit: 20, NeedTotal: true, NeedPagination: true, Fields: []string{"id", "name"}}
}

type testUser struct {
	ID   int
	Name string
}

// ============================================================================
// CacheKeyBuilder 测试
// ============================================================================

func TestDefaultCacheKeyBuilderStability(t *testing.T) {
	ctx := context.Background()
	kb := DefaultCacheKeyBuilder{
		Prefix: "users",
		Hints:  CacheKeyHints{Filter: map[string]any{"status": "active"}, Sort: map[string]any{"id": "desc"}, Extra: map[string]any{"tenant_id": "t1"}},
	}
	meta := baseMeta()
	k1 := kb.Build(ctx, meta)
	k2 := kb.Build(ctx, meta)
	if k1 != k2 {
		t.Fatalf("expected stable key, got %s != %s", k1, k2)
	}
}

func TestDefaultCacheKeyBuilderIsolationByFilterAndSort(t *testing.T) {
	ctx := context.Background()
	meta := baseMeta()
	b1 := DefaultCacheKeyBuilder{Prefix: "users", Hints: CacheKeyHints{Filter: map[string]any{"status": "active"}, Sort: map[string]any{"id": "asc"}}}
	b2 := DefaultCacheKeyBuilder{Prefix: "users", Hints: CacheKeyHints{Filter: map[string]any{"status": "inactive"}, Sort: map[string]any{"id": "asc"}}}
	k1 := b1.Build(ctx, meta)
	k2 := b2.Build(ctx, meta)
	if k1 == k2 {
		t.Fatalf("expected keys to differ when filter changes")
	}
}

func TestDefaultCacheKeyBuilderPrefixIsolation(t *testing.T) {
	ctx := context.Background()
	meta := baseMeta()
	k1 := DefaultCacheKeyBuilder{Prefix: "users"}.Build(ctx, meta)
	k2 := DefaultCacheKeyBuilder{Prefix: "orders"}.Build(ctx, meta)
	if k1 == k2 {
		t.Fatalf("expected keys to differ for different prefix")
	}
}

func TestDefaultCacheKeyBuilderWithoutHints(t *testing.T) {
	ctx := context.Background()
	meta := baseMeta()
	kb := DefaultCacheKeyBuilder{Prefix: "users"}
	if kb.Build(ctx, meta) == "" {
		t.Fatalf("key should not be empty when hints empty")
	}
}

func TestDefaultCacheKeyBuilderHintsProvider(t *testing.T) {
	ctx := context.Background()
	meta := baseMeta()
	// 无静态 Hints 时使用 HintsProvider
	b1 := DefaultCacheKeyBuilder{Prefix: "users", HintsProvider: func(ctx context.Context) CacheKeyHints {
		return CacheKeyHints{Extra: map[string]any{"tenant_id": "auto"}}
	}}
	// 有静态 Hints 时忽略 HintsProvider
	b2 := DefaultCacheKeyBuilder{Prefix: "users", Hints: CacheKeyHints{Extra: map[string]any{"tenant_id": "manual"}}, HintsProvider: func(ctx context.Context) CacheKeyHints {
		return CacheKeyHints{Extra: map[string]any{"tenant_id": "auto"}}
	}}
	k1 := b1.Build(ctx, meta)
	k2 := b2.Build(ctx, meta)
	if k1 == k2 {
		t.Fatalf("static hints should override provider hints")
	}
}

// ============================================================================
// CacheMiddleware 集成测试
// ============================================================================

func TestCacheMiddlewareWithDefaultKeyBuilderHit(t *testing.T) {
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: core.QueryMeta{DataSource: core.Gorm, Start: 0, Limit: 10, NeedTotal: true, NeedPagination: true, Fields: []string{"id"}}}

	ctx := context.Background()
	calls := 0
	keyBuilder := DefaultCacheKeyBuilder{Prefix: "user-list", Hints: CacheKeyHints{Extra: map[string]any{"tenant_id": "tenant-a"}}}
	mw := CacheMiddlewareWithKeyBuilder[testUser](cache, time.Minute, keyBuilder)
	next := func(ctx context.Context) (core.Result[testUser], error) {
		calls++
		return &core.ListResult[testUser]{Items: []*testUser{{ID: 1, Name: "A"}}, Total: 1}, nil
	}
	_, _ = mw(ctx, mq, next)
	_, _ = mw(ctx, mq, next)
	if calls != 1 {
		t.Fatalf("expected backend called once due to cache hit, got %d", calls)
	}
}

func TestCacheMiddlewareWithNilKeyBuilder(t *testing.T) {
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}

	ctx := context.Background()
	mw := CacheMiddlewareWithKeyBuilder[testUser](cache, time.Minute, nil)
	_, err := mw(ctx, mq, func(ctx context.Context) (core.Result[testUser], error) {
		return &core.ListResult[testUser]{Items: []*testUser{{ID: 1}}, Total: 1}, nil
	})
	if err != nil {
		t.Fatalf("nil keyBuilder should not cause error: %v", err)
	}
}

func TestCacheMiddlewarePreservesCursorPageResult(t *testing.T) {
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}

	ctx := context.Background()
	calls := 0
	mw := CacheMiddlewareWithKeyBuilder[testUser](cache, time.Minute, DefaultCacheKeyBuilder{Prefix: "user-page"})
	next := func(ctx context.Context) (core.Result[testUser], error) {
		calls++
		return &core.CursorPageResult[testUser]{
			Items:            []*testUser{{ID: 1, Name: "A"}},
			Total:            3,
			HasMore:          true,
			NextCursorValues: []any{1},
		}, nil
	}

	_, _ = mw(ctx, mq, next)
	result, err := mw(ctx, mq, next)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected backend called once due to cache hit, got %d", calls)
	}
	page, ok := result.(*core.CursorPageResult[testUser])
	if !ok {
		t.Fatalf("expected cursor page result from cache, got %T", result)
	}
	if !page.HasMore || len(page.NextCursorValues) != 1 || page.NextCursorValues[0] != 1 {
		t.Fatalf("cursor page metadata was not preserved: %+v", page)
	}
}

func TestDefaultCacheKeyBuilderIsolatesCursorValues(t *testing.T) {
	ctx := context.Background()
	kb := DefaultCacheKeyBuilder{Prefix: "users"}
	page1 := baseMeta()
	page1.IsCursorQuery = true
	page1.CursorFields = []string{"id"}
	page1.CursorValues = []any{int64(1)}

	page2 := page1
	page2.CursorValues = []any{int64(2)}

	samePage := page1
	samePage.CursorValues = []any{int64(1)}

	if kb.Build(ctx, page1) == kb.Build(ctx, page2) {
		t.Fatal("expected cache keys to differ when cursor values change")
	}
	if kb.Build(ctx, page1) != kb.Build(ctx, samePage) {
		t.Fatal("expected cache keys to match for the same cursor values")
	}
}

func TestCacheMiddlewarePreservesTypedCursorValues(t *testing.T) {
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}
	mq.meta.IsCursorQuery = true
	mq.meta.CursorFields = []string{"created_at", "id"}
	mq.meta.CursorValues = []any{int64(100), uint32(1)}

	ctx := context.Background()
	calls := 0
	stamp := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	mw := CacheMiddlewareWithKeyBuilder[testUser](cache, time.Minute, DefaultCacheKeyBuilder{Prefix: "user-page"})
	next := func(ctx context.Context) (core.Result[testUser], error) {
		calls++
		return &core.CursorPageResult[testUser]{
			Items:            []*testUser{{ID: 1, Name: "A"}},
			Total:            3,
			HasMore:          true,
			NextCursorValues: []any{int64(1700000000), uint32(500), stamp, "tok-1"},
		}, nil
	}

	_, _ = mw(ctx, mq, next)
	result, err := mw(ctx, mq, next)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected backend called once due to cache hit, got %d", calls)
	}
	page, ok := result.(*core.CursorPageResult[testUser])
	if !ok {
		t.Fatalf("expected cursor page result from cache, got %T", result)
	}
	if len(page.NextCursorValues) != 4 {
		t.Fatalf("expected 4 cursor values, got %#v", page.NextCursorValues)
	}
	if _, ok := page.NextCursorValues[0].(int64); !ok || page.NextCursorValues[0].(int64) != 1700000000 {
		t.Fatalf("expected int64 cursor, got %T %[1]v", page.NextCursorValues[0])
	}
	if _, ok := page.NextCursorValues[1].(uint32); !ok || page.NextCursorValues[1].(uint32) != 500 {
		t.Fatalf("expected uint32 cursor, got %T %[1]v", page.NextCursorValues[1])
	}
	gotTime, ok := page.NextCursorValues[2].(time.Time)
	if !ok || !gotTime.Equal(stamp) {
		t.Fatalf("expected time cursor %v, got %T %[2]v", stamp, page.NextCursorValues[2])
	}
	if page.NextCursorValues[3] != "tok-1" {
		t.Fatalf("expected string cursor, got %#v", page.NextCursorValues[3])
	}
}

func TestCacheMiddlewareRestoresLegacyNumericCursorAsInt64(t *testing.T) {
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}
	ctx := context.Background()
	key := "legacy-cursor"
	cache.Set(ctx, key, []byte(`{"kind":1,"items":[{"ID":1,"Name":"A"}],"total":3,"has_more":true,"next_cursor_values":[1]}`), time.Minute)

	mw := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
		return key
	})
	result, err := mw(ctx, mq, func(context.Context) (core.Result[testUser], error) {
		t.Fatal("legacy cache hit should not call next")
		return nil, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	page, ok := result.(*core.CursorPageResult[testUser])
	if !ok {
		t.Fatalf("expected cursor page result, got %T", result)
	}
	if len(page.NextCursorValues) != 1 {
		t.Fatalf("expected one cursor value, got %#v", page.NextCursorValues)
	}
	if _, ok := page.NextCursorValues[0].(int64); !ok || page.NextCursorValues[0].(int64) != 1 {
		t.Fatalf("expected legacy number to restore as int64(1), got %T %[1]v", page.NextCursorValues[0])
	}
}

func TestCacheMiddlewareBypassesPITQuery(t *testing.T) {
	ctx := context.Background()
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}
	mq.meta.IsCursorQuery = true
	mq.meta.IsPITQuery = true

	cached := cacheResult[testUser]{
		Kind:  core.ResultKindCursorPage,
		Items: []*testUser{{ID: 99}},
		Total: 99,
	}
	data, err := json.Marshal(cached)
	if err != nil {
		t.Fatalf("failed to marshal cache result: %v", err)
	}
	cache.Set(ctx, "pit", data, time.Minute)

	keyCalls := 0
	nextCalls := 0
	mw := CacheMiddleware[testUser](cache, time.Minute, func(ctx context.Context, b builder.Querier[testUser]) string {
		keyCalls++
		return "pit"
	})

	result, err := mw(ctx, mq, func(ctx context.Context) (core.Result[testUser], error) {
		nextCalls++
		return &core.CursorPageResult[testUser]{
			Items:   []*testUser{{ID: 1}},
			Total:   1,
			HasMore: true,
		}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if keyCalls != 0 {
		t.Fatalf("expected PIT query to bypass key builder, got %d calls", keyCalls)
	}
	if nextCalls != 1 {
		t.Fatalf("expected next to be called once, got %d", nextCalls)
	}
	if result.GetTotal() != 1 || result.GetItems()[0].ID != 1 {
		t.Fatalf("expected live PIT result, got %+v", result)
	}
}

// TestCloneCacheIsolation 验证 Clone 后各实例使用不同 DefaultCacheKeyBuilder 互不干扰
func TestCloneCacheIsolation(t *testing.T) {
	cache := newMockCache()
	ctx := context.Background()
	meta := baseMeta()

	// 模拟两个 Clone 实例各自使用不同 hints 的 keyBuilder
	kb1 := DefaultCacheKeyBuilder{Prefix: "users", Hints: CacheKeyHints{Filter: map[string]any{"status": "active"}}}
	kb2 := DefaultCacheKeyBuilder{Prefix: "users", Hints: CacheKeyHints{Filter: map[string]any{"status": "inactive"}}}

	k1 := kb1.Build(ctx, meta)
	k2 := kb2.Build(ctx, meta)

	if k1 == k2 {
		t.Fatalf("different hints should produce different cache keys")
	}

	// 验证各自缓存独立
	cache.Set(ctx, k1, []byte(`{"list":[{"ID":1}],"total":1}`), time.Minute)
	if _, ok := cache.Get(ctx, k2); ok {
		t.Fatalf("cache for k1 should not be accessible via k2")
	}
}

func TestDefaultCacheKeyBuilderUsesSHA256(t *testing.T) {
	key := DefaultCacheKeyBuilder{Prefix: "users"}.Build(context.Background(), baseMeta())
	if !strings.HasPrefix(key, "qb:cache:") {
		t.Fatalf("unexpected prefix: %s", key)
	}
	hexPart := strings.TrimPrefix(key, "qb:cache:")
	if len(hexPart) != 64 {
		t.Fatalf("expected sha256 hex length 64, got %d (%s)", len(hexPart), key)
	}
}

func TestCacheMiddlewareNilPassthrough(t *testing.T) {
	mq := &mockQuerier[testUser]{meta: baseMeta()}
	called := 0
	mw := CacheMiddleware[testUser](nil, time.Minute, nil)
	_, err := mw(context.Background(), mq, func(context.Context) (core.Result[testUser], error) {
		called++
		return &core.ListResult[testUser]{Total: 1}, nil
	})
	if err != nil || called != 1 {
		t.Fatalf("nil cache should pass through, called=%d err=%v", called, err)
	}
}

func TestCacheMiddlewareSingleflight(t *testing.T) {
	cache := newMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	mw := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
		return "same"
	})
	next := func(context.Context) (core.Result[testUser], error) {
		calls.Add(1)
		close(started)
		<-release
		return &core.ListResult[testUser]{Total: 3}, nil
	}
	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := mw(context.Background(), mq, next)
			errCh <- err
		}()
	}
	<-started
	close(release)
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to call next once, got %d", got)
	}
}

type deleteCache struct {
	mockCache
}

func (d *deleteCache) Delete(_ context.Context, key string) error {
	delete(d.store, key)
	return nil
}

func TestDeleteCache(t *testing.T) {
	cache := &deleteCache{mockCache: mockCache{store: map[string][]byte{"k": []byte("v")}}}
	if err := DeleteCache(context.Background(), cache, "k"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(context.Background(), "k"); ok {
		t.Fatal("expected key to be deleted")
	}
	if err := DeleteCache(context.Background(), newMockCache(), "k"); !errors.Is(err, ErrCacheDeleteUnsupported) {
		t.Fatalf("expected unsupported delete, got %v", err)
	}
}

type syncMockCache struct {
	mu    sync.Mutex
	store map[string][]byte
}

func newSyncMockCache() *syncMockCache { return &syncMockCache{store: map[string][]byte{}} }
func (m *syncMockCache) Get(_ context.Context, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.store[key]
	return v, ok
}
func (m *syncMockCache) Set(_ context.Context, key string, value []byte, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store[key] = value
}

func TestDefaultCacheKeyBuilderIsolatesQueryCursorAndQueryPage(t *testing.T) {
	ctx := context.Background()
	kb := DefaultCacheKeyBuilder{Prefix: "users"}

	cursorMeta := baseMeta()
	cursorMeta.IsCursorQuery = true
	cursorMeta.IsPageQuery = false
	cursorMeta.CursorFields = []string{"id"}

	pageMeta := cursorMeta
	pageMeta.IsPageQuery = true

	if kb.Build(ctx, cursorMeta) == kb.Build(ctx, pageMeta) {
		t.Fatal("QueryCursor and QueryPage must produce distinct cache keys to prevent HasMore poisoning")
	}
}

func TestCacheMiddlewareSingleflightContextCancellationIsolation(t *testing.T) {
	cache := newSyncMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}

	t.Run("first caller cancel does not abort second waiter", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		mw := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
			return "ctx-isolation"
		})
		next := func(ctx context.Context) (core.Result[testUser], error) {
			close(started)
			select {
			case <-release:
				return &core.ListResult[testUser]{Items: []*testUser{{ID: 7, Name: "ok"}}, Total: 1}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := mw(ctx1, mq, next)
			err1Ch <- err
		}()
		<-started

		res2Ch := make(chan core.Result[testUser], 1)
		err2Ch := make(chan error, 1)
		go func() {
			res, err := mw(context.Background(), mq, next)
			res2Ch <- res
			err2Ch <- err
		}()

		// 等第二个等待者挂载到同一 flight 后取消第一个调用方
		time.Sleep(20 * time.Millisecond)
		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller 1 context.Canceled, got %v", err)
		}

		close(release)
		if err := <-err2Ch; err != nil {
			t.Fatalf("caller 2 must not fail when caller 1 cancels: %v", err)
		}
		res2 := <-res2Ch
		if res2 == nil || len(res2.GetItems()) != 1 || res2.GetItems()[0].ID != 7 {
			t.Fatalf("unexpected caller 2 result: %+v", res2)
		}
	})

	t.Run("canceling all waiters cancels underlying query context", func(t *testing.T) {
		started := make(chan struct{})
		flightCanceled := make(chan struct{})
		mw := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
			return "all-cancel"
		})
		next := func(ctx context.Context) (core.Result[testUser], error) {
			close(started)
			<-ctx.Done()
			close(flightCanceled)
			return nil, ctx.Err()
		}

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := mw(ctx, mq, next)
			errCh <- err
		}()
		<-started
		cancel()

		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		select {
		case <-flightCanceled:
		case <-time.After(time.Second):
			t.Fatal("expected underlying flight context to cancel when all waiters cancel")
		}
	})
}

func TestCacheMiddlewareSingleflightReturnsIsolatedResultCopies(t *testing.T) {
	cache := newSyncMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}
	started := make(chan struct{})
	release := make(chan struct{})
	mw := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
		return "isolated-copy"
	})
	next := func(context.Context) (core.Result[testUser], error) {
		close(started)
		<-release
		return &core.ListResult[testUser]{
			Items: []*testUser{{ID: 1, Name: "Alice"}},
			Total: 1,
		}, nil
	}

	results := make(chan core.Result[testUser], 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := mw(context.Background(), mq, next)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			results <- res
		}()
	}
	<-started
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(results)

	r1 := <-results
	r2 := <-results
	r1.GetItems()[0].Name = "Mutated"
	if r2.GetItems()[0].Name != "Alice" {
		t.Fatalf("mutating caller 1 result corrupted caller 2 result: %q", r2.GetItems()[0].Name)
	}
}

func TestCacheMiddlewareSkipsEmptyKeyNonPositiveTTLAndNilResult(t *testing.T) {
	cache := newSyncMockCache()
	mq := &mockQuerier[testUser]{meta: baseMeta()}

	// ttl <= 0 透传且不写缓存
	mwZeroTTL := CacheMiddleware[testUser](cache, 0, func(context.Context, builder.Querier[testUser]) string {
		return "zero-ttl"
	})
	calls := 0
	for range 2 {
		_, err := mwZeroTTL(context.Background(), mq, func(context.Context) (core.Result[testUser], error) {
			calls++
			return &core.ListResult[testUser]{Total: 1}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("ttl<=0 should bypass cache, got calls=%d", calls)
	}

	// 空 key 透传且不写缓存
	mwEmptyKey := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
		return ""
	})
	calls = 0
	for range 2 {
		_, err := mwEmptyKey(context.Background(), mq, func(context.Context) (core.Result[testUser], error) {
			calls++
			return &core.ListResult[testUser]{Total: 1}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("empty key should bypass cache, got calls=%d", calls)
	}

	// nil result 不写缓存
	mwNil := CacheMiddleware[testUser](cache, time.Minute, func(context.Context, builder.Querier[testUser]) string {
		return "nil-res"
	})
	res, err := mwNil(context.Background(), mq, func(context.Context) (core.Result[testUser], error) {
		return nil, nil
	})
	if err != nil || res != nil {
		t.Fatalf("expected nil result without error, got res=%v err=%v", res, err)
	}
	if _, hit := cache.Get(context.Background(), "nil-res"); hit {
		t.Fatal("nil result must not be written into cache")
	}
}
