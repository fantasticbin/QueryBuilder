package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	queryagg "github.com/fantasticbin/QueryBuilder/v2/agg"
	"github.com/fantasticbin/QueryBuilder/v2/core"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type aggregateCacheRow struct {
	Total int64 `json:"total" bson:"total"`
}

func TestAggregateCacheMiddlewareHit(t *testing.T) {
	t.Parallel()

	cache := newMockCache()
	data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{}))
	builder := queryagg.NewMongoBuilder[aggregateCacheRow](data)
	builder.SetSpec(queryagg.Spec{
		Metrics: []queryagg.Metric{{Func: queryagg.Count, Alias: "total"}},
	})
	builder.Use(AggregateCacheMiddlewareWithKeyBuilder[aggregateCacheRow](
		cache,
		time.Minute,
		AggregateDefaultCacheKeyBuilder{
			Prefix: "orders",
			Hints:  CacheKeyHints{Filter: map[string]any{"status": "paid"}},
		},
	))
	queryCount := 0
	builder.Use(func(
		context.Context,
		queryagg.Querier[aggregateCacheRow],
		queryagg.Handler[aggregateCacheRow],
	) (*queryagg.Result[aggregateCacheRow], error) {
		queryCount++
		return &queryagg.Result[aggregateCacheRow]{Rows: []*aggregateCacheRow{{Total: 7}}, Total: 42}, nil
	})

	for range 2 {
		result, err := builder.Query(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result.Rows) != 1 || result.Rows[0].Total != 7 || result.Total != 42 {
			t.Fatalf("unexpected result: %+v", result)
		}
	}
	if queryCount != 1 {
		t.Fatalf("expected one backend query, got %d", queryCount)
	}
}

func TestAggregateDefaultCacheKeyBuilderIsolation(t *testing.T) {
	t.Parallel()

	builder := AggregateDefaultCacheKeyBuilder{Prefix: "orders"}
	base := queryagg.Meta{
		DataSource: core.MongoDB,
		Spec:       queryagg.Spec{Metrics: []queryagg.Metric{{Func: queryagg.Count, Alias: "total"}}},
	}
	baseKey := builder.Build(context.Background(), base)
	changed := base
	changed.Spec.Metrics = []queryagg.Metric{{Func: queryagg.Sum, Field: "amount", Alias: "total"}}
	changedKey := builder.Build(context.Background(), changed)
	if baseKey == changedKey {
		t.Fatal("different aggregate specs must not share a cache key")
	}

	changedStart := base
	changedStart.Start = 10
	changedStart.Spec.Start = 10
	if baseKey == builder.Build(context.Background(), changedStart) {
		t.Fatal("different aggregate page starts must not share a cache key")
	}

	changedNeedTotal := base
	changedNeedTotal.NeedTotal = true
	if baseKey == builder.Build(context.Background(), changedNeedTotal) {
		t.Fatal("different aggregate total settings must not share a cache key")
	}

	changedTotalLimit := base
	changedTotalLimit.TotalLimit = 1000
	if baseKey == builder.Build(context.Background(), changedTotalLimit) {
		t.Fatal("different aggregate total limits must not share a cache key")
	}

	if baseKey != builder.Build(context.Background(), base) {
		t.Fatal("equivalent aggregate metadata must produce a stable key")
	}
}

func TestAggregateDefaultCacheKeyBuilderNoRedundantPaginationKeys(t *testing.T) {
	t.Parallel()

	builder := AggregateDefaultCacheKeyBuilder{Prefix: "orders"}
	meta := queryagg.Meta{
		DataSource: core.MongoDB,
		Spec: queryagg.Spec{
			Metrics: []queryagg.Metric{{Func: queryagg.Count, Alias: "total"}},
			Start:   5,
			Limit:   20,
		},
		Start:      5,
		NeedTotal:  true,
		TotalLimit: 100,
	}
	fromBuilder := builder.Build(context.Background(), meta)

	// Rebuild the canonical payload WITHOUT the redundant pagination.start/limit
	// to prove Build no longer carries them — Spec already serializes Start/Limit.
	payload := map[string]any{
		"prefix":     "orders",
		"datasource": meta.DataSource.String(),
		"spec":       meta.Spec,
		"pagination": map[string]any{
			"need_total":  meta.NeedTotal,
			"total_limit": meta.TotalLimit,
		},
	}
	sum := sha256.Sum256([]byte(canonicalCachePayload(payload)))
	expected := "qb:agg:cache:" + hex.EncodeToString(sum[:])
	if fromBuilder != expected {
		t.Fatal("cache key still depends on redundant pagination.start/limit")
	}
}

func TestAggregateCacheMiddlewareSingleflightIsolationAndGuards(t *testing.T) {
	t.Parallel()

	cache := newSyncMockCache()
	data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{}))
	b := queryagg.NewMongoBuilder[aggregateCacheRow](data)
	b.Count("total")

	t.Run("first caller cancel does not abort second waiter and results are isolated", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		mw := AggregateCacheMiddleware[aggregateCacheRow](cache, time.Minute, func(context.Context, queryagg.Querier[aggregateCacheRow]) string {
			return "agg-sf"
		})
		next := func(ctx context.Context) (*queryagg.Result[aggregateCacheRow], error) {
			close(started)
			select {
			case <-release:
				return &queryagg.Result[aggregateCacheRow]{Rows: []*aggregateCacheRow{{Total: 9}}, Total: 1}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := mw(ctx1, b, next)
			err1Ch <- err
		}()
		<-started

		results := make(chan *queryagg.Result[aggregateCacheRow], 2)
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := mw(context.Background(), b, next)
				if err != nil {
					t.Errorf("waiter unexpected error: %v", err)
					return
				}
				results <- res
			}()
		}

		time.Sleep(20 * time.Millisecond)
		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller 1 context.Canceled, got %v", err)
		}

		close(release)
		wg.Wait()
		close(results)

		r1 := <-results
		r2 := <-results
		r1.Rows[0].Total = 999
		if r2.Rows[0].Total != 9 {
			t.Fatalf("mutating waiter 1 result corrupted waiter 2 result: %d", r2.Rows[0].Total)
		}
	})

	t.Run("empty key and non-positive ttl bypass cache", func(t *testing.T) {
		calls := 0
		mwZero := AggregateCacheMiddleware[aggregateCacheRow](cache, 0, func(context.Context, queryagg.Querier[aggregateCacheRow]) string {
			return "agg-zero"
		})
		mwEmpty := AggregateCacheMiddleware[aggregateCacheRow](cache, time.Minute, func(context.Context, queryagg.Querier[aggregateCacheRow]) string {
			return ""
		})
		for _, mw := range []queryagg.Middleware[aggregateCacheRow]{mwZero, mwEmpty} {
			for range 2 {
				_, err := mw(context.Background(), b, func(context.Context) (*queryagg.Result[aggregateCacheRow], error) {
					calls++
					return &queryagg.Result[aggregateCacheRow]{Total: 1}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if calls != 4 {
			t.Fatalf("expected 4 uncached calls, got %d", calls)
		}
	})
}
