package builder

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"gorm.io/gorm"
)

// cursorPipelineStub 嵌入 unsupportedQuerier[CursorTestEntity] 仅覆盖中间件流水线所需接口，
// 同时实现 CursorValueOverlayer 以验证批次游标写入 GetQueryMeta。
type cursorPipelineStub struct {
	unsupportedQuerier[CursorTestEntity]
	meta        core.QueryMeta
	overlay     []any
	overlaySet  bool
	middlewares []Middleware[CursorTestEntity]
}

func (s *cursorPipelineStub) GetQueryMeta() core.QueryMeta {
	meta := s.meta
	if !s.overlaySet {
		return meta
	}
	if s.overlay == nil {
		meta.CursorValues = nil
		return meta
	}
	meta.CursorValues = append([]any(nil), s.overlay...)
	return meta
}

func (s *cursorPipelineStub) OverlayCursorValues(values []any) {
	s.overlaySet = true
	if values == nil {
		s.overlay = nil
		return
	}
	s.overlay = append([]any(nil), values...)
}

func (s *cursorPipelineStub) getMiddlewares() []Middleware[CursorTestEntity] { return s.middlewares }
func (s *cursorPipelineStub) getQuerierRef() Querier[CursorTestEntity]       { return s }
func (s *cursorPipelineStub) getBeforeHook() BeforeQueryHook                 { return nil }
func (s *cursorPipelineStub) getAfterHook() AfterQueryHook[CursorTestEntity] { return nil }
func (s *cursorPipelineStub) setStartTime(time.Time)                         {}

// bareCursorPipelineStub 实现 Querier 与 middlewareProvider，但不实现 CursorValueOverlayer，
// 用于验证自定义 Querier 未接入批次游标覆盖时的静默降级行为。
type bareCursorPipelineStub struct {
	unsupportedQuerier[CursorTestEntity]
	meta        core.QueryMeta
	middlewares []Middleware[CursorTestEntity]
}

var _ Querier[CursorTestEntity] = (*bareCursorPipelineStub)(nil)

func (s *bareCursorPipelineStub) GetQueryMeta() core.QueryMeta { return s.meta }
func (s *bareCursorPipelineStub) getMiddlewares() []Middleware[CursorTestEntity] {
	return s.middlewares
}
func (s *bareCursorPipelineStub) getQuerierRef() Querier[CursorTestEntity]       { return s }
func (s *bareCursorPipelineStub) getBeforeHook() BeforeQueryHook                 { return nil }
func (s *bareCursorPipelineStub) getAfterHook() AfterQueryHook[CursorTestEntity] { return nil }
func (s *bareCursorPipelineStub) setStartTime(time.Time)                         {}

// TestMiddleware_ChainOrder 验证多中间件按洋葱圈顺序包裹执行，并配合前后置钩子透传结果。
func TestMiddleware_ChainOrder(t *testing.T) {
	t.Parallel()

	var order []string
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
	b := NewGormBuilder[qbtest.TestEntity](data)
	b.SetBeforeQueryHook(func(ctx context.Context) context.Context {
		order = append(order, "before_hook")
		return ctx
	})
	b.SetAfterQueryHook(func(ctx context.Context, res core.Result[qbtest.TestEntity], err error) {
		order = append(order, "after_hook")
	})
	b.Use(func(
		ctx context.Context,
		q Querier[qbtest.TestEntity],
		next func(context.Context) (core.Result[qbtest.TestEntity], error),
	) (core.Result[qbtest.TestEntity], error) {
		order = append(order, "mw1_before")
		res, err := next(ctx)
		order = append(order, "mw1_after")
		return res, err
	})
	b.Use(func(
		ctx context.Context,
		q Querier[qbtest.TestEntity],
		next func(context.Context) (core.Result[qbtest.TestEntity], error),
	) (core.Result[qbtest.TestEntity], error) {
		order = append(order, "mw2_before")
		res, err := next(ctx)
		order = append(order, "mw2_after")
		return res, err
	})
	b.Use(func(
		ctx context.Context,
		q Querier[qbtest.TestEntity],
		next func(context.Context) (core.Result[qbtest.TestEntity], error),
	) (core.Result[qbtest.TestEntity], error) {
		order = append(order, "handler")
		return &core.ListResult[qbtest.TestEntity]{
			Items: []*qbtest.TestEntity{{ID: 1, Name: "Alice", Age: 20}},
			Total: 1,
		}, nil
	})

	result, err := b.QueryList(t.Context())
	qbtest.AssertNoError(t, err)
	qbtest.AssertListResult(t, result, []*qbtest.TestEntity{{ID: 1, Name: "Alice", Age: 20}}, 1)
	qbtest.AssertStringSliceEqual(t, order, []string{
		"before_hook",
		"mw1_before",
		"mw2_before",
		"handler",
		"mw2_after",
		"mw1_after",
		"after_hook",
	})
}

func TestExecutePageWithMiddlewares_UsesCursorPageResult(t *testing.T) {
	t.Parallel()

	var middlewareSawPage, hookSawPage bool
	mc := &middlewareContext[CursorTestEntity]{
		limit:       2,
		needTotal:   true,
		onStartTime: func(time.Time) {},
		middlewares: []Middleware[CursorTestEntity]{
			func(ctx context.Context, builder Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				result, err := next(ctx)
				page, ok := result.(*core.CursorPageResult[CursorTestEntity])
				if !ok {
					t.Fatalf("expected middleware to receive CursorPageResult, got %T", result)
				}
				if !page.HasMore || len(page.NextCursorValues) != 1 || page.NextCursorValues[0] != uint32(2) {
					t.Fatalf("middleware received incomplete page metadata: %+v", page)
				}
				middlewareSawPage = true
				return result, err
			},
		},
		afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
			page, ok := result.(*core.CursorPageResult[CursorTestEntity])
			if !ok {
				t.Fatalf("expected hook to receive CursorPageResult, got %T", result)
			}
			if !page.HasMore || len(page.NextCursorValues) != 1 || page.NextCursorValues[0] != uint32(2) {
				t.Fatalf("hook received incomplete page metadata: %+v", page)
			}
			hookSawPage = true
		},
	}

	wantItems := []*CursorTestEntity{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}}
	result, err := mc.executePageWithMiddlewares(t.Context(), func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return wantItems, []any{uint32(2)}, 10, true, nil
	})
	qbtest.AssertNoError(t, err)
	qbtest.AssertCursorPageResult(t, result, wantItems, 10, true, []any{uint32(2)})
	if !middlewareSawPage || !hookSawPage {
		t.Fatalf("expected both middleware (%v) and afterHook (%v) to observe CursorPageResult", middlewareSawPage, hookSawPage)
	}
}

func TestResolveQueryTotal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		needTotal bool
		itemCount int
		count     int64
		want      int64
	}{
		{name: "needTotal_true_keeps_zero_count", needTotal: true, itemCount: 3, count: 0, want: 0},
		{name: "needTotal_false_falls_back_to_item_count", needTotal: false, itemCount: 3, count: 0, want: 3},
		{name: "needTotal_true_uses_exact_count", needTotal: true, itemCount: 3, count: 10, want: 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveQueryTotal(tt.needTotal, tt.itemCount, tt.count); got != tt.want {
				t.Fatalf("resolveQueryTotal(%v, %d, %d) = %d, want %d", tt.needTotal, tt.itemCount, tt.count, got, tt.want)
			}
		})
	}
}

func TestOpenCursorWithMiddlewares_Pipeline(t *testing.T) {
	t.Parallel()

	t.Run("restores_cached_next_cursor", func(t *testing.T) {
		t.Parallel()
		seen := make([][]any, 0, 2)
		backendCalls := 0
		stub := &cursorPipelineStub{
			meta: core.QueryMeta{
				DataSource:     core.Gorm,
				Limit:          2,
				NeedPagination: false,
				IsCursorQuery:  true,
				CursorFields:   []string{"id"},
			},
		}
		stub.middlewares = []Middleware[CursorTestEntity]{
			func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				cursor := append([]any(nil), q.GetQueryMeta().CursorValues...)
				seen = append(seen, cursor)
				if len(cursor) > 0 {
					return &core.CursorPageResult[CursorTestEntity]{
						Items:            []*CursorTestEntity{{ID: 3, Name: "cached"}},
						NextCursorValues: []any{uint32(3)},
					}, nil
				}
				return next(ctx)
			},
		}

		mc := newMiddlewareContext[CursorTestEntity](stub)
		cur := mc.openCursor(t.Context(), func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			backendCalls++
			if !isFirstBatch || cursorValues != nil {
				t.Fatalf("backend should only run the first batch, cursor=%v first=%v", cursorValues, isFirstBatch)
			}
			return []*CursorTestEntity{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}}, []any{uint32(2)}, 0, false, nil
		}, nil)
		defer func() { _ = cur.Close() }()

		var names []string
		for cur.Next() {
			names = append(names, cur.Item().Name)
		}
		qbtest.AssertNoError(t, cur.Err())
		if backendCalls != 1 {
			t.Fatalf("expected backend once, got %d", backendCalls)
		}
		qbtest.AssertStringSliceEqual(t, names, []string{"Alice", "Bob", "cached"})
		if len(seen) != 2 || len(seen[0]) != 0 || len(seen[1]) != 1 || seen[1][0] != uint32(2) {
			t.Fatalf("unexpected middleware cursor observations: %v", seen)
		}
	})

	t.Run("silently_degrades_without_overlay", func(t *testing.T) {
		t.Parallel()
		observed := make([][]any, 0, 2)
		stub := &bareCursorPipelineStub{
			meta: core.QueryMeta{
				DataSource:    core.Gorm,
				Limit:         2,
				IsCursorQuery: true,
				CursorFields:  []string{"id"},
			},
			middlewares: []Middleware[CursorTestEntity]{
				func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
					observed = append(observed, append([]any(nil), q.GetQueryMeta().CursorValues...))
					return next(ctx)
				},
			},
		}

		mc := newMiddlewareContext[CursorTestEntity](stub)
		cur := mc.openCursor(t.Context(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			if !first {
				return nil, nil, 0, false, nil
			}
			return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 0, false, nil
		}, nil)
		defer func() { _ = cur.Close() }()

		var seen int
		for cur.Next() {
			seen++
		}
		qbtest.AssertNoError(t, cur.Err())
		if seen != 2 {
			t.Fatalf("expected 2 items, got %d", seen)
		}
		if len(observed) != 2 || observed[0] != nil || observed[1] != nil {
			t.Fatalf("expected nil CursorValues without overlay, got %v", observed)
		}
	})

	t.Run("propagates_precise_has_more", func(t *testing.T) {
		t.Parallel()
		var observedHasMore []bool
		stub := &cursorPipelineStub{
			meta: core.QueryMeta{
				DataSource:    core.Gorm,
				Limit:         2,
				IsCursorQuery: true,
				CursorFields:  []string{"id"},
			},
			middlewares: []Middleware[CursorTestEntity]{
				func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
					result, err := next(ctx)
					if result != nil {
						observedHasMore = append(observedHasMore, result.GetHasMore())
					}
					return result, err
				},
			},
		}

		mc := newMiddlewareContext[CursorTestEntity](stub)
		cur := mc.openCursor(t.Context(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			if !first {
				return nil, nil, 0, false, nil
			}
			return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 0, false, nil
		}, nil)
		defer func() { _ = cur.Close() }()

		for cur.Next() {
		}
		qbtest.AssertNoError(t, cur.Err())
		if len(observedHasMore) == 0 || observedHasMore[0] {
			t.Fatalf("expected first batch HasMore=false (precise more from fetchBatch), got %v", observedHasMore)
		}
	})

	t.Run("no_middleware_fast_path_per_batch_hook_and_defensive_cursor", func(t *testing.T) {
		t.Parallel()
		var observedMetaCursors [][]any
		var hookSizes []int
		var hookHasMore []bool
		var hookTotals []int64

		stub := &cursorPipelineStub{
			meta: core.QueryMeta{Limit: 2, NeedPagination: false, NeedTotal: true, IsCursorQuery: true},
		}
		mc := &middlewareContext[CursorTestEntity]{
			querierRef: stub,
			limit:      2,
			needTotal:  true,
			afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				qbtest.AssertNoError(t, err)
				hookSizes = append(hookSizes, len(result.GetItems()))
				hookHasMore = append(hookHasMore, result.GetHasMore())
				hookTotals = append(hookTotals, result.GetTotal())
				if cv := result.GetNextCursorValues(); len(cv) > 0 {
					cv[0] = uint32(888)
				}
			},
		}

		cur := mc.openCursor(t.Context(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			observedMetaCursors = append(observedMetaCursors, append([]any(nil), stub.GetQueryMeta().CursorValues...))
			if first {
				return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 5, true, nil
			}
			return []*CursorTestEntity{{ID: 3}}, []any{uint32(3)}, 0, false, nil
		}, nil)
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(ids, []uint32{1, 2, 3}) {
			t.Fatalf("expected ids [1 2 3], got %v", ids)
		}
		if len(observedMetaCursors) != 2 || len(observedMetaCursors[0]) != 0 || observedMetaCursors[1][0] != uint32(2) {
			t.Fatalf("expected overlay cursor progression [[] [2]], got %v", observedMetaCursors)
		}
		if !slices.Equal(hookSizes, []int{2, 1}) {
			t.Fatalf("expected per-batch hook sizes [2 1], got %v", hookSizes)
		}
		if !slices.Equal(hookHasMore, []bool{true, false}) {
			t.Fatalf("expected hook HasMore [true false], got %v", hookHasMore)
		}
		if !slices.Equal(hookTotals, []int64{5, 5}) {
			t.Fatalf("expected hook totals [5 5], got %v", hookTotals)
		}
	})

	t.Run("no_middleware_fast_path_empty_result_fires_after_hook_once", func(t *testing.T) {
		t.Parallel()
		var hookSizes []int
		stub := &cursorPipelineStub{
			meta: core.QueryMeta{Limit: 2, NeedPagination: false, IsCursorQuery: true},
		}
		mc := &middlewareContext[CursorTestEntity]{
			querierRef: stub,
			limit:      2,
			afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				qbtest.AssertNoError(t, err)
				hookSizes = append(hookSizes, len(result.GetItems()))
			},
		}

		cur := mc.openCursor(t.Context(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			return nil, nil, 0, false, nil
		}, nil)
		defer func() { _ = cur.Close() }()

		for cur.Next() {
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(hookSizes, []int{0}) {
			t.Fatalf("expected one empty-result hook, got %v", hookSizes)
		}
	})

	t.Run("no_middleware_fast_path_error_on_second_batch_notifies_after_hook", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("batch 2 failed")
		var hookErrs []error
		stub := &cursorPipelineStub{meta: core.QueryMeta{Limit: 2, IsCursorQuery: true}}
		mc := &middlewareContext[CursorTestEntity]{
			querierRef: stub,
			limit:      2,
			afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				if result == nil {
					t.Fatal("AfterQueryHook should always receive non-nil Result")
				}
				hookErrs = append(hookErrs, err)
			},
		}

		cur := mc.openCursor(t.Context(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			if first {
				return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 0, false, nil
			}
			return nil, nil, 0, false, boom
		}, nil)
		defer func() { _ = cur.Close() }()

		for cur.Next() {
		}
		qbtest.AssertErrorIs(t, cur.Err(), boom)
		if len(hookErrs) != 2 || hookErrs[0] != nil || !errors.Is(hookErrs[1], boom) {
			t.Fatalf("expected hook errors [nil boom], got %v", hookErrs)
		}
	})
}
