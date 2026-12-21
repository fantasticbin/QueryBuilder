package builder

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

// --- 1. List 构造与 GetQueryMeta（对应 list.go:33-76, 441-454） ---

func TestList_GetQueryMeta(t *testing.T) {
	t.Parallel()

	t.Run("zero_before_query_or_querier", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]()
		meta := list.GetQueryMeta()
		if meta.DataSource != 0 || meta.Limit != 0 {
			t.Fatalf("expected zero QueryMeta, got %+v", meta)
		}
	})

	t.Run("NewListWithData_prepopulates_snapshot_and_falls_back_to_default_data", func(t *testing.T) {
		t.Parallel()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		if got := list.GetQueryMeta().DataSource; got != Gorm {
			t.Fatalf("expected DataSource Gorm, got %v", got)
		}

		// 不传 WithData 时默认回退到 l.data，且 SetDataSource 清空历史快照
		list.Use(qbtest.EmptyListMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
		_, err := list.Query(t.Context(), WithLimit(33))
		qbtest.AssertNoError(t, err)
		if got := list.GetQueryMeta().Limit; got != 33 {
			t.Fatalf("expected snapshot limit=33, got %d", got)
		}

		list.SetDataSource(MongoDB)
		if got := list.GetQueryMeta(); got.DataSource != 0 || got.Limit != 0 {
			t.Fatalf("expected SetDataSource with nil querier to clear snapshot, got %+v", got)
		}
	})

	t.Run("SetQuerier_delegates_to_custom_querier", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		mockQuerier := NewMockQuerier[qbtest.TestEntity](ctrl)
		want := core.QueryMeta{DataSource: Gorm, Start: 10, Limit: 20, NeedTotal: true}
		mockQuerier.EXPECT().GetQueryMeta().Return(want)

		list := NewList[qbtest.TestEntity]()
		list.SetQuerier(mockQuerier)
		if got := list.GetQueryMeta(); got.DataSource != want.DataSource || got.Start != want.Start || got.Limit != want.Limit || got.NeedTotal != want.NeedTotal {
			t.Fatalf("expected meta %+v, got %+v", want, got)
		}
	})
}

// --- 2. List.Query（对应 list.go:291-303） ---

func TestList_Query(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("backend query failed")

	tests := []struct {
		name      string
		opts      []QueryOption
		withHooks bool
		mockSetup func(ctx context.Context, m *MockQuerier[qbtest.TestEntity])
		wantItems []*qbtest.TestEntity
		wantTotal int64
		wantErr   error
	}{
		{
			name:      "forwards_all_options_hooks_and_middleware",
			opts:      []QueryOption{WithStart(5), WithLimit(20), WithNeedTotal(false), WithNeedPagination(true), WithFields("id", "name")},
			withHooks: true,
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(5)).Return(m)
				m.EXPECT().SetLimit(uint32(20)).Return(m)
				m.EXPECT().SetNeedTotal(false).Return(m)
				m.EXPECT().SetNeedPagination(true).Return(m)
				m.EXPECT().SetFields("id", "name").Return(m)
				m.EXPECT().SetBeforeQueryHook(gomock.Any()).Return(m)
				m.EXPECT().SetAfterQueryHook(gomock.Any()).Return(m)
				m.EXPECT().Use(gomock.Any()).Return(m)
				m.EXPECT().QueryList(ctx).Return(&core.ListResult[qbtest.TestEntity]{
					Items: []*qbtest.TestEntity{{ID: 1, Name: "Alice", Age: 25}},
					Total: 1,
				}, nil)
			},
			wantItems: []*qbtest.TestEntity{{ID: 1, Name: "Alice", Age: 25}},
			wantTotal: 1,
		},
		{
			name: "empty_result",
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(defaultStart)).Return(m)
				m.EXPECT().SetLimit(uint32(defaultLimit)).Return(m)
				m.EXPECT().SetNeedTotal(defaultNeedTotal).Return(m)
				m.EXPECT().SetNeedPagination(defaultNeedPagination).Return(m)
				m.EXPECT().Use(gomock.Any()).Return(m)
				m.EXPECT().QueryList(ctx).Return(&core.ListResult[qbtest.TestEntity]{Total: 0}, nil)
			},
			wantItems: nil,
			wantTotal: 0,
		},
		{
			name: "propagates_querier_error",
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(gomock.Any()).Return(m)
				m.EXPECT().SetLimit(gomock.Any()).Return(m)
				m.EXPECT().SetNeedTotal(gomock.Any()).Return(m)
				m.EXPECT().SetNeedPagination(gomock.Any()).Return(m)
				m.EXPECT().Use(gomock.Any()).Return(m)
				m.EXPECT().QueryList(ctx).Return(nil, wantErr)
			},
			wantErr: wantErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			ctrl := gomock.NewController(t)
			m := NewMockQuerier[qbtest.TestEntity](ctrl)
			tt.mockSetup(ctx, m)

			list := NewList[qbtest.TestEntity]()
			list.SetQuerier(m)
			list.Use(qbtest.PassthroughMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
			if tt.withHooks {
				list.SetBeforeQueryHook(func(ctx context.Context) context.Context { return ctx })
				list.SetAfterQueryHook(func(context.Context, core.Result[qbtest.TestEntity], error) {})
			}

			result, err := list.Query(ctx, tt.opts...)
			if tt.wantErr != nil {
				qbtest.AssertErrorIs(t, err, tt.wantErr)
				return
			}
			qbtest.AssertNoError(t, err)
			qbtest.AssertListResult(t, result, tt.wantItems, tt.wantTotal)
		})
	}

	t.Run("hooks_actually_run_on_concrete_builder", func(t *testing.T) {
		t.Parallel()
		type ctxKey struct{}
		var sawCtxVal string
		var afterTotal int64

		list := NewListWithData[qbtest.TestEntity](Gorm, NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		list.SetBeforeQueryHook(func(ctx context.Context) context.Context {
			return context.WithValue(ctx, ctxKey{}, "trace-1")
		})
		list.SetAfterQueryHook(func(ctx context.Context, res core.Result[qbtest.TestEntity], err error) {
			qbtest.AssertNoError(t, err)
			afterTotal = res.GetTotal()
		})
		list.Use(func(ctx context.Context, q Querier[qbtest.TestEntity], next func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
			sawCtxVal, _ = ctx.Value(ctxKey{}).(string)
			return &core.ListResult[qbtest.TestEntity]{Items: []*qbtest.TestEntity{{ID: 1}}, Total: 9}, nil
		})

		res, err := list.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if sawCtxVal != "trace-1" || afterTotal != 9 || res.Total != 9 {
			t.Fatalf("expected ctx=trace-1 total=9, got ctx=%q afterTotal=%d resTotal=%d", sawCtxVal, afterTotal, res.Total)
		}
	})
}

func TestList_Query_StateIsolationAndBackendOptions(t *testing.T) {
	t.Parallel()

	t.Run("does_not_reuse_concrete_querier_state", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			base func() Querier[qbtest.TestEntity]
		}{
			{name: "gorm", base: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
			}},
			{name: "mongo", base: func() Querier[qbtest.TestEntity] {
				return NewMongoBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
			}},
			{name: "elasticsearch", base: func() Querier[qbtest.TestEntity] {
				return NewElasticSearchBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{})), "idx")
			}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				baseBuilder := tt.base()
				list := NewList[qbtest.TestEntity]()
				list.SetQuerier(baseBuilder)

				var capturedFields [][]string
				list.Use(func(
					ctx context.Context,
					q Querier[qbtest.TestEntity],
					next func(context.Context) (core.Result[qbtest.TestEntity], error),
				) (core.Result[qbtest.TestEntity], error) {
					capturedFields = append(capturedFields, q.GetQueryMeta().Fields)
					return &core.ListResult[qbtest.TestEntity]{}, nil
				})

				_, err := list.Query(t.Context(), WithFields("id"))
				qbtest.AssertNoError(t, err)
				_, err = list.Query(t.Context())
				qbtest.AssertNoError(t, err)

				if len(capturedFields) != 2 {
					t.Fatalf("expected 2 middleware calls, got %d", len(capturedFields))
				}
				qbtest.AssertStringSliceEqual(t, capturedFields[0], []string{"id"})
				if len(capturedFields[1]) != 0 {
					t.Fatalf("expected second query fields empty, got %v", capturedFields[1])
				}
				if len(baseBuilder.GetQueryMeta().Fields) != 0 {
					t.Fatalf("expected injected base builder unmodified, got %v", baseBuilder.GetQueryMeta().Fields)
				}
			})
		}
	})

	t.Run("applies_es_backend_options_including_pit_id", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]()
		list.SetDataSource(ElasticSearch)

		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			eb, ok := q.(*ElasticSearchBuilder[qbtest.TestEntity])
			if !ok {
				t.Fatalf("expected *ElasticSearchBuilder[qbtest.TestEntity], got %T", q)
			}
			if eb.index != "users" || eb.pitID != "pit-123" || eb.pitKeepAlive != 2*time.Minute {
				t.Fatalf("unexpected ES options: index=%q pitID=%q keepAlive=%v", eb.index, eb.pitID, eb.pitKeepAlive)
			}
			return &core.ListResult[qbtest.TestEntity]{}, nil
		})

		_, err := list.Query(t.Context(),
			WithData(NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))),
			WithESIndex("users"),
			WithPITID("pit-123"),
			WithPitKeepAlive(2*time.Minute),
		)
		qbtest.AssertNoError(t, err)
	})

	t.Run("applies_total_limit_without_mutating_base_builder", func(t *testing.T) {
		t.Parallel()
		baseBuilder := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		list := NewList[qbtest.TestEntity]()
		list.SetQuerier(baseBuilder)

		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			if got := q.GetQueryMeta().TotalLimit; got != 1000 {
				t.Fatalf("expected total limit 1000, got %d", got)
			}
			return &core.ListResult[qbtest.TestEntity]{}, nil
		})

		_, err := list.Query(t.Context(), WithTotalLimit(1000))
		qbtest.AssertNoError(t, err)
		if got := baseBuilder.GetQueryMeta().TotalLimit; got != 0 {
			t.Fatalf("expected base builder total limit to remain 0, got %d", got)
		}
	})

	t.Run("concurrent_query_and_get_query_meta_no_race", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			if q.GetQueryMeta().IsPageQuery {
				return &core.CursorPageResult[qbtest.TestEntity]{Items: []*qbtest.TestEntity{{ID: 1}}, Total: 1}, nil
			}
			return &core.ListResult[qbtest.TestEntity]{Items: []*qbtest.TestEntity{{ID: 1}}, Total: 1}, nil
		})

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				for j := range 20 {
					limit := uint32((i+j)%10 + 1)
					if j%2 == 0 {
						if _, err := list.Query(ctx, WithLimit(limit), WithFields("id", "name")); err != nil {
							t.Errorf("Query unexpected error: %v", err)
							return
						}
					} else {
						if _, err := list.QueryPage(ctx, WithLimit(limit), WithCursorField("id")); err != nil {
							t.Errorf("QueryPage unexpected error: %v", err)
							return
						}
					}
					meta := list.GetQueryMeta()
					if len(meta.Fields) > 0 {
						meta.Fields[0] = "mutated"
					}
				}
			})
		}
		wg.Wait()
	})
}

func TestList_UnsupportedDataSource(t *testing.T) {
	t.Parallel()

	const unknownDS core.DataSource = 99
	data := NewDBProxyWithAdapters()

	t.Run("Query", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]().SetDataSource(unknownDS)
		_, err := list.Query(t.Context(), WithData(data))
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})

	t.Run("QueryCursor", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]().SetDataSource(unknownDS)
		_, err := qbtest.CollectSeqErr(list.QueryCursor(t.Context(), WithData(data), WithCursorField("id")))
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})

	t.Run("QueryPage", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]().SetDataSource(unknownDS)
		res, err := list.QueryPage(t.Context(), WithData(data), WithCursorField("id"))
		if res != nil {
			t.Fatalf("expected nil result, got %v", res)
		}
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})

	t.Run("OpenCursor", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]().SetDataSource(unknownDS)
		cur, err := list.OpenCursor(t.Context(), WithData(data), WithCursorField("id"))
		if cur != nil {
			t.Fatalf("expected nil cursor, got %v", cur)
		}
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})

	t.Run("Explain", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]().SetDataSource(unknownDS)
		_, err := list.Explain(t.Context(), WithData(data))
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})
}

// --- 3. List.QueryCursor（对应 list.go:308-323） ---

func TestList_QueryCursor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		opts           []QueryOption
		withHooks      bool
		withMiddleware bool
		mockSetup      func(ctx context.Context, m *MockQuerier[qbtest.TestEntity])
		wantIDs        []uint32
	}{
		{
			name: "basic_single_field_with_pagination_and_total",
			opts: []QueryOption{WithCursorField("id"), WithLimit(10), WithNeedPagination(true), WithNeedTotal(true)},
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(0)).Return(m)
				m.EXPECT().SetLimit(uint32(10)).Return(m)
				m.EXPECT().SetNeedTotal(true).Return(m)
				m.EXPECT().SetNeedPagination(true).Return(m)
				m.EXPECT().SetCursorField("id").Return(m)
				m.EXPECT().QueryCursor(ctx).Return(func(yield func(*qbtest.TestEntity, error) bool) {
					if !yield(&qbtest.TestEntity{ID: 1, Name: "Alice"}, nil) {
						return
					}
					yield(&qbtest.TestEntity{ID: 2, Name: "Bob"}, nil)
				})
			},
			wantIDs: []uint32{1, 2},
		},
		{
			name:           "multi_field_cursor_values_hooks_and_middleware",
			opts:           []QueryOption{WithCursorField("created_at", "id"), WithCursorValue(int64(100), uint32(5)), WithLimit(20), WithNeedPagination(false), WithNeedTotal(false)},
			withHooks:      true,
			withMiddleware: true,
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(0)).Return(m)
				m.EXPECT().SetLimit(uint32(20)).Return(m)
				m.EXPECT().SetNeedTotal(false).Return(m)
				m.EXPECT().SetNeedPagination(false).Return(m)
				m.EXPECT().SetCursorField("created_at", "id").Return(m)
				m.EXPECT().SetCursorValue(int64(100), uint32(5)).Return(m)
				m.EXPECT().SetBeforeQueryHook(gomock.Any()).Return(m)
				m.EXPECT().SetAfterQueryHook(gomock.Any()).Return(m)
				m.EXPECT().Use(gomock.Any()).Return(m)
				m.EXPECT().QueryCursor(ctx).Return(func(yield func(*qbtest.TestEntity, error) bool) {
					yield(&qbtest.TestEntity{ID: 6, Name: "Frank"}, nil)
				})
			},
			wantIDs: []uint32{6},
		},
		{
			name: "with_start_option",
			opts: []QueryOption{WithCursorField("id"), WithStart(100)},
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(100)).Return(m)
				m.EXPECT().SetLimit(uint32(defaultLimit)).Return(m)
				m.EXPECT().SetNeedTotal(defaultNeedTotal).Return(m)
				m.EXPECT().SetNeedPagination(defaultNeedPagination).Return(m)
				m.EXPECT().SetCursorField("id").Return(m)
				m.EXPECT().QueryCursor(ctx).Return(func(yield func(*qbtest.TestEntity, error) bool) {
					yield(&qbtest.TestEntity{ID: 101, Name: "User101"}, nil)
				})
			},
			wantIDs: []uint32{101},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			ctrl := gomock.NewController(t)
			m := NewMockQuerier[qbtest.TestEntity](ctrl)
			tt.mockSetup(ctx, m)

			list := NewList[qbtest.TestEntity]()
			list.SetQuerier(m)
			if tt.withHooks {
				list.SetBeforeQueryHook(func(ctx context.Context) context.Context { return ctx })
				list.SetAfterQueryHook(func(context.Context, core.Result[qbtest.TestEntity], error) {})
			}
			if tt.withMiddleware {
				list.Use(qbtest.PassthroughMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
			}

			items, err := qbtest.CollectSeqErr(list.QueryCursor(ctx, tt.opts...))
			qbtest.AssertNoError(t, err)
			gotIDs := make([]uint32, 0, len(items))
			for _, it := range items {
				gotIDs = append(gotIDs, it.ID)
			}
			if !slices.Equal(gotIDs, tt.wantIDs) {
				t.Fatalf("expected IDs %v, got %v", tt.wantIDs, gotIDs)
			}
		})
	}
}

func TestList_QueryCursor_PanicRecoveryAndMetaRefresh(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	t.Run("recovers_init_phase_panic_via_recoverCursorError", func(t *testing.T) {
		t.Parallel()
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		list.SetScope(func(Querier[qbtest.TestEntity]) {
			panic("scope init boom")
		})

		_, gotErr := qbtest.CollectSeqErr(list.QueryCursor(t.Context(), WithCursorField("id")))
		if gotErr == nil || !strings.Contains(gotErr.Error(), "query cursor panic recovered") || !strings.Contains(gotErr.Error(), "scope init boom") {
			t.Fatalf("expected recovered init panic error, got %v", gotErr)
		}
	})

	t.Run("recovers_middleware_and_before_hook_panic_during_iteration", func(t *testing.T) {
		t.Parallel()

		t.Run("middleware", func(t *testing.T) {
			t.Parallel()
			list := NewListWithData[qbtest.TestEntity](Gorm, data)
			list.Use(func(context.Context, Querier[qbtest.TestEntity], func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
				panic("middleware exploded")
			})
			_, gotErr := qbtest.CollectSeqErr(list.QueryCursor(t.Context(), WithCursorField("id"), WithLimit(2)))
			if gotErr == nil || !strings.Contains(gotErr.Error(), "query cursor panic recovered") || !strings.Contains(gotErr.Error(), "middleware exploded") {
				t.Fatalf("expected recovered panic error, got %v", gotErr)
			}
		})

		t.Run("before_hook", func(t *testing.T) {
			t.Parallel()
			list := NewListWithData[qbtest.TestEntity](Gorm, data)
			list.SetBeforeQueryHook(func(ctx context.Context) context.Context {
				panic("before hook boom")
			})
			_, gotErr := qbtest.CollectSeqErr(list.QueryCursor(t.Context(), WithCursorField("id")))
			if gotErr == nil || !strings.Contains(gotErr.Error(), "before hook boom") {
				t.Fatalf("expected recovered beforeHook panic, got %v", gotErr)
			}
		})
	})

	t.Run("does_not_swallow_caller_loop_panic", func(t *testing.T) {
		t.Parallel()
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		list.Use(func(context.Context, Querier[qbtest.TestEntity], func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
			return &core.CursorPageResult[qbtest.TestEntity]{
				Items:            []*qbtest.TestEntity{{ID: 1, Name: "Alice"}},
				NextCursorValues: []any{uint32(1)},
			}, nil
		})

		var caught any
		func() {
			defer func() { caught = recover() }()
			for _, err := range list.QueryCursor(t.Context(), WithCursorField("id"), WithLimit(2)) {
				qbtest.AssertNoError(t, err)
				panic("caller loop bug")
			}
		}()
		if caught != "caller loop bug" {
			t.Fatalf("expected caller panic to propagate untouched, got %v", caught)
		}
	})

	t.Run("nil_seq_and_post_break_upstream_panic", func(t *testing.T) {
		t.Parallel()
		// nil 迭代器安全退出
		ctrl := gomock.NewController(t)
		m := NewMockQuerier[qbtest.TestEntity](ctrl)
		m.EXPECT().SetStart(gomock.Any()).Return(m)
		m.EXPECT().SetLimit(gomock.Any()).Return(m)
		m.EXPECT().SetNeedTotal(gomock.Any()).Return(m)
		m.EXPECT().SetNeedPagination(gomock.Any()).Return(m)
		m.EXPECT().QueryCursor(gomock.Any()).Return(iter.Seq2[*qbtest.TestEntity, error](nil))

		list := NewList[qbtest.TestEntity]().SetQuerier(m)
		items, err := qbtest.CollectSeqErr(list.QueryCursor(t.Context()))
		qbtest.AssertNoError(t, err)
		if len(items) != 0 {
			t.Fatalf("expected 0 items from nil seq, got %d", len(items))
		}

		// 调用方 break 后上游 defer panic 必须原样传播（stopped == true）
		ctrl2 := gomock.NewController(t)
		m2 := NewMockQuerier[qbtest.TestEntity](ctrl2)
		m2.EXPECT().SetStart(gomock.Any()).Return(m2)
		m2.EXPECT().SetLimit(gomock.Any()).Return(m2)
		m2.EXPECT().SetNeedTotal(gomock.Any()).Return(m2)
		m2.EXPECT().SetNeedPagination(gomock.Any()).Return(m2)
		m2.EXPECT().QueryCursor(gomock.Any()).Return(func(yield func(*qbtest.TestEntity, error) bool) {
			defer func() { panic("upstream cleanup boom") }()
			yield(&qbtest.TestEntity{ID: 1}, nil)
		})

		list2 := NewList[qbtest.TestEntity]().SetQuerier(m2)
		var caught any
		func() {
			defer func() { caught = recover() }()
			for _, err := range list2.QueryCursor(t.Context()) {
				qbtest.AssertNoError(t, err)
				break
			}
		}()
		if caught != "upstream cleanup boom" {
			t.Fatalf("expected post-break upstream panic to propagate, got %v", caught)
		}
	})

	t.Run("refreshes_meta_start_time_after_iteration", func(t *testing.T) {
		t.Parallel()
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		list.Use(func(context.Context, Querier[qbtest.TestEntity], func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
			return &core.CursorPageResult[qbtest.TestEntity]{
				Items:            []*qbtest.TestEntity{{ID: 1, Name: "Alice"}},
				NextCursorValues: []any{uint32(1)},
			}, nil
		})

		items, err := qbtest.CollectSeqErr(list.QueryCursor(t.Context(), WithCursorField("id"), WithLimit(2)))
		qbtest.AssertNoError(t, err)
		if len(items) != 1 {
			t.Fatalf("expected 1 item, got %d", len(items))
		}
		if list.GetQueryMeta().StartTime.IsZero() {
			t.Fatal("expected List.GetQueryMeta() to refresh StartTime after iteration")
		}
	})
}

// --- 4. List.OpenCursor（对应 list.go:328-368） ---

type closableOpenCursorStub[R any] struct {
	unsupportedQuerier[R]
	openFn  func(context.Context) (*Cursor[R], error)
	closeFn func() error
}

func (s *closableOpenCursorStub[R]) OpenCursor(ctx context.Context) (*Cursor[R], error) {
	return s.openFn(ctx)
}

func (s *closableOpenCursorStub[R]) Close() error {
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}

func TestList_OpenCursor(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	t.Run("streams_with_isolated_builder_and_refreshes_meta", func(t *testing.T) {
		t.Parallel()
		baseBuilder := NewGormBuilder[qbtest.TestEntity](data)
		list := NewList[qbtest.TestEntity]()
		list.SetQuerier(baseBuilder)
		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			if len(q.GetQueryMeta().CursorValues) == 0 {
				return &core.CursorPageResult[qbtest.TestEntity]{
					Items:            []*qbtest.TestEntity{{ID: 1, Name: "A"}, {ID: 2, Name: "B"}},
					Total:            3,
					NextCursorValues: []any{uint32(2)},
				}, nil
			}
			return &core.CursorPageResult[qbtest.TestEntity]{
				Items:            []*qbtest.TestEntity{{ID: 3, Name: "C"}},
				Total:            0,
				NextCursorValues: []any{uint32(3)},
			}, nil
		})

		cur, err := list.OpenCursor(
			t.Context(),
			WithCursorField("id"),
			WithLimit(2),
			WithNeedPagination(false),
			WithNeedTotal(true),
		)
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.NextBatch() {
			for _, item := range cur.Batch() {
				ids = append(ids, item.ID)
			}
			_ = list.GetQueryMeta()
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(ids, []uint32{1, 2, 3}) {
			t.Fatalf("expected [1 2 3], got %v", ids)
		}
		if cur.Total() != 3 {
			t.Fatalf("expected Total=3, got %d", cur.Total())
		}
		if baseBuilder.GetQueryMeta().IsCursorQuery || len(baseBuilder.builder.middlewares) != 0 {
			t.Fatalf("injected base builder must stay isolated, got meta=%+v", baseBuilder.GetQueryMeta())
		}
		if list.GetQueryMeta().StartTime.IsZero() {
			t.Fatal("expected List.GetQueryMeta() to record StartTime")
		}
	})

	t.Run("querier_without_CursorOpener_returns_error", func(t *testing.T) {
		t.Parallel()
		ctrl := gomock.NewController(t)
		list := NewList[qbtest.TestEntity]().SetQuerier(NewMockQuerier[qbtest.TestEntity](ctrl))
		cur, err := list.OpenCursor(t.Context(), WithCursorField("id"))
		if cur != nil {
			t.Fatalf("expected nil cursor, got %v", cur)
		}
		qbtest.AssertErrorIs(t, err, ErrCursorOpenerNotSupported)
	})

	t.Run("recovers_open_panic", func(t *testing.T) {
		t.Parallel()
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		list.SetBeforeQueryHook(func(ctx context.Context) context.Context {
			panic("open hook exploded")
		})
		cur, err := list.OpenCursor(t.Context(), WithCursorField("id"))
		if cur != nil || err == nil || !strings.Contains(err.Error(), "open cursor panic recovered") || !strings.Contains(err.Error(), "open hook exploded") {
			t.Fatalf("expected recovered open panic error, got cur=%v err=%v", cur, err)
		}
	})

	t.Run("recovers_pull_panic", func(t *testing.T) {
		t.Parallel()
		list := NewListWithData[qbtest.TestEntity](Gorm, data)
		list.Use(func(context.Context, Querier[qbtest.TestEntity], func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
			panic("pull middleware exploded")
		})
		cur, err := list.OpenCursor(t.Context(), WithCursorField("id"))
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		if cur.Next() {
			t.Fatal("expected Next()=false after middleware panic")
		}
		if cur.Err() == nil || !strings.Contains(cur.Err().Error(), "open cursor panic recovered") || !strings.Contains(cur.Err().Error(), "pull middleware exploded") {
			t.Fatalf("expected recovered pull panic in cur.Err(), got %v", cur.Err())
		}
	})

	t.Run("closes_isolated_querier_on_open_error", func(t *testing.T) {
		t.Parallel()
		const ds core.DataSource = 201
		type openErrEntity struct{ ID uint32 }
		t.Cleanup(func() { RegisterBuilder[openErrEntity](ds, nil) })

		var closeCount int
		openErr := errors.New("open backend failed")
		RegisterBuilder[openErrEntity](ds, func(*core.DBProxy) Querier[openErrEntity] {
			return &closableOpenCursorStub[openErrEntity]{
				unsupportedQuerier: unsupportedQuerier[openErrEntity]{dataSource: ds},
				openFn:             func(context.Context) (*Cursor[openErrEntity], error) { return nil, openErr },
				closeFn:            func() error { closeCount++; return nil },
			}
		})

		list := NewListWithData[openErrEntity](ds, NewDBProxyWithAdapters())
		cur, err := list.OpenCursor(t.Context(), WithCursorField("id"))
		if cur != nil {
			t.Fatalf("expected nil cursor, got %v", cur)
		}
		qbtest.AssertErrorIs(t, err, openErr)
		if closeCount != 1 {
			t.Fatalf("expected isolated querier closed once on open error, got %d", closeCount)
		}
	})

	t.Run("closes_isolated_querier_on_open_panic", func(t *testing.T) {
		t.Parallel()
		const ds core.DataSource = 202
		type openPanicEntity struct{ ID uint32 }
		t.Cleanup(func() { RegisterBuilder[openPanicEntity](ds, nil) })

		var closeCount int
		RegisterBuilder[openPanicEntity](ds, func(*core.DBProxy) Querier[openPanicEntity] {
			return &closableOpenCursorStub[openPanicEntity]{
				unsupportedQuerier: unsupportedQuerier[openPanicEntity]{dataSource: ds},
				openFn:             func(context.Context) (*Cursor[openPanicEntity], error) { panic("open exploded") },
				closeFn:            func() error { closeCount++; return nil },
			}
		})

		list := NewListWithData[openPanicEntity](ds, NewDBProxyWithAdapters())
		cur, err := list.OpenCursor(t.Context(), WithCursorField("id"))
		if cur != nil || err == nil || !strings.Contains(err.Error(), "open exploded") {
			t.Fatalf("expected recovered panic error, got cur=%v err=%v", cur, err)
		}
		if closeCount != 1 {
			t.Fatalf("expected isolated querier closed once on open panic, got %d", closeCount)
		}
	})

	t.Run("hands_off_close_ownership_on_open_success", func(t *testing.T) {
		t.Parallel()
		const ds core.DataSource = 203
		type openOKEntity struct{ ID uint32 }
		t.Cleanup(func() { RegisterBuilder[openOKEntity](ds, nil) })

		var closeCount int
		RegisterBuilder[openOKEntity](ds, func(*core.DBProxy) Querier[openOKEntity] {
			stub := &closableOpenCursorStub[openOKEntity]{
				unsupportedQuerier: unsupportedQuerier[openOKEntity]{dataSource: ds},
				closeFn:            func() error { closeCount++; return nil },
			}
			stub.openFn = func(ctx context.Context) (*Cursor[openOKEntity], error) {
				return &Cursor[openOKEntity]{
					ctx:       ctx,
					batchSize: 1,
					idx:       -1,
					fetchBatch: func(context.Context, []any, bool) ([]*openOKEntity, []any, int64, bool, error) {
						return nil, nil, 0, false, nil
					},
					onClose: stub.Close,
				}, nil
			}
			return stub
		})

		list := NewListWithData[openOKEntity](ds, NewDBProxyWithAdapters())
		cur, err := list.OpenCursor(t.Context(), WithCursorField("id"))
		qbtest.AssertNoError(t, err)
		if cur == nil || closeCount != 0 {
			t.Fatalf("expected valid cursor with 0 premature closes, got cur=%v closeCount=%d", cur, closeCount)
		}
		qbtest.AssertNoError(t, cur.Close())
		if closeCount != 1 {
			t.Fatalf("expected close once via cur.Close(), got %d", closeCount)
		}
	})
}

// --- 5. List.QueryPage 与 List.QueryPageWithPIT（对应 list.go:373-412） ---

func TestList_QueryPage(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("query page failed")

	tests := []struct {
		name           string
		opts           []QueryOption
		withHooks      bool
		withMiddleware bool
		mockSetup      func(ctx context.Context, m *MockQuerier[qbtest.TestEntity])
		wantItems      []*qbtest.TestEntity
		wantTotal      int64
		wantHasMore    bool
		wantNextCursor []any
		wantErr        error
	}{
		{
			name: "basic_page_with_total_and_next_cursor",
			opts: []QueryOption{WithCursorField("id"), WithLimit(2), WithNeedTotal(true)},
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(0)).Return(m)
				m.EXPECT().SetLimit(uint32(2)).Return(m)
				m.EXPECT().SetNeedTotal(true).Return(m)
				m.EXPECT().SetNeedPagination(true).Return(m)
				m.EXPECT().SetCursorField("id").Return(m)
				m.EXPECT().QueryPage(ctx).Return(&core.CursorPageResult[qbtest.TestEntity]{
					Items:            []*qbtest.TestEntity{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}},
					Total:            10,
					HasMore:          true,
					NextCursorValues: []any{uint32(2)},
				}, nil)
			},
			wantItems:      []*qbtest.TestEntity{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}},
			wantTotal:      10,
			wantHasMore:    true,
			wantNextCursor: []any{uint32(2)},
		},
		{
			name:           "multi_field_cursor_values_with_hooks_and_middleware",
			opts:           []QueryOption{WithCursorField("created_at", "id"), WithCursorValue(int64(100), uint32(2)), WithLimit(2)},
			withHooks:      true,
			withMiddleware: true,
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(0)).Return(m)
				m.EXPECT().SetLimit(uint32(2)).Return(m)
				m.EXPECT().SetNeedTotal(true).Return(m)
				m.EXPECT().SetNeedPagination(true).Return(m)
				m.EXPECT().SetCursorField("created_at", "id").Return(m)
				m.EXPECT().SetCursorValue(int64(100), uint32(2)).Return(m)
				m.EXPECT().SetBeforeQueryHook(gomock.Any()).Return(m)
				m.EXPECT().SetAfterQueryHook(gomock.Any()).Return(m)
				m.EXPECT().Use(gomock.Any()).Return(m)
				m.EXPECT().QueryPage(ctx).Return(&core.CursorPageResult[qbtest.TestEntity]{
					Items:            []*qbtest.TestEntity{{ID: 3, Name: "Charlie"}},
					Total:            5,
					HasMore:          false,
					NextCursorValues: nil,
				}, nil)
			},
			wantItems:      []*qbtest.TestEntity{{ID: 3, Name: "Charlie"}},
			wantTotal:      5,
			wantHasMore:    false,
			wantNextCursor: nil,
		},
		{
			name: "propagates_querier_error",
			opts: []QueryOption{WithCursorField("id")},
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(gomock.Any()).Return(m)
				m.EXPECT().SetLimit(gomock.Any()).Return(m)
				m.EXPECT().SetNeedTotal(gomock.Any()).Return(m)
				m.EXPECT().SetNeedPagination(gomock.Any()).Return(m)
				m.EXPECT().SetCursorField("id").Return(m)
				m.EXPECT().QueryPage(ctx).Return(nil, wantErr)
			},
			wantErr: wantErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			ctrl := gomock.NewController(t)
			m := NewMockQuerier[qbtest.TestEntity](ctrl)
			tt.mockSetup(ctx, m)

			list := NewList[qbtest.TestEntity]().SetQuerier(m)
			if tt.withHooks {
				list.SetBeforeQueryHook(func(ctx context.Context) context.Context { return ctx })
				list.SetAfterQueryHook(func(context.Context, core.Result[qbtest.TestEntity], error) {})
			}
			if tt.withMiddleware {
				list.Use(qbtest.PassthroughMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
			}

			got, err := list.QueryPage(ctx, tt.opts...)
			if tt.wantErr != nil {
				qbtest.AssertErrorIs(t, err, tt.wantErr)
				return
			}
			qbtest.AssertNoError(t, err)
			qbtest.AssertCursorPageResult(t, got, tt.wantItems, tt.wantTotal, tt.wantHasMore, tt.wantNextCursor)
		})
	}

	t.Run("closes_ephemeral_elasticsearch_pit", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 10})
		list := NewList[qbtest.TestEntity]().SetDataSource(ElasticSearch)

		var captured *ElasticSearchBuilder[qbtest.TestEntity]
		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			es, ok := q.(*ElasticSearchBuilder[qbtest.TestEntity])
			if !ok {
				t.Fatalf("expected *ElasticSearchBuilder, got %T", q)
			}
			es.cursorPitID = "pit-ephemeral"
			captured = es
			return &core.CursorPageResult[qbtest.TestEntity]{
				Items:            []*qbtest.TestEntity{{ID: 1}},
				Total:            10,
				HasMore:          true,
				NextCursorValues: []any{1},
			}, nil
		})

		page, err := list.QueryPage(t.Context(),
			WithData(NewDBProxyWithAdapters(NewElasticSearchAdapter(client))),
			WithESIndex("users"),
			WithCursorField("id"),
		)
		qbtest.AssertNoError(t, err)
		if !page.HasMore || captured == nil || captured.cursorPitID != "" {
			t.Fatalf("expected ephemeral PIT closed after List.QueryPage, hasMore=%v captured=%v", page.HasMore, captured)
		}
		closedBodies := stub.ClosedPITBodies()
		if len(closedBodies) != 1 || !strings.Contains(closedBodies[0], `"pit-ephemeral"`) {
			t.Fatalf("expected DELETE /_pit for pit-ephemeral, got %v", closedBodies)
		}
	})
}

func TestList_QueryPageWithPIT(t *testing.T) {
	t.Parallel()

	t.Run("rejects_non_es_builder", func(t *testing.T) {
		t.Parallel()
		list := NewListWithData[qbtest.TestEntity](Gorm, NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		_, err := list.QueryPageWithPIT(t.Context(), WithCursorField("id"))
		qbtest.AssertErrorIs(t, err, ErrPITRequiresESBuilder)
	})

	t.Run("rejects_cursor_without_pit_id", func(t *testing.T) {
		t.Parallel()
		list := NewList[qbtest.TestEntity]().SetDataSource(ElasticSearch)
		_, err := list.QueryPageWithPIT(t.Context(),
			WithData(NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))),
			WithESIndex("users"),
			WithCursorField("id"),
			WithCursorValue(uint32(10)),
		)
		qbtest.AssertErrorIs(t, err, ErrPITCursorWithoutPITID)
	})

	t.Run("succeeds_with_pit_id_and_refreshes_meta", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5, PitID: "pit-next"})
		data := NewDBProxyWithAdapters(NewElasticSearchAdapter(client))
		list := NewListWithData[qbtest.TestEntity](ElasticSearch, data)

		page, err := list.QueryPageWithPIT(t.Context(),
			WithESIndex("users"),
			WithCursorField("id"),
			WithCursorValue(float64(2)),
			WithPITID("pit-next"),
			WithLimit(2),
		)
		qbtest.AssertNoError(t, err)
		if !page.HasMore || page.PitID != "pit-next" || len(page.Items) != 2 || page.Items[0].ID != 3 {
			t.Fatalf("unexpected PIT page: %+v", page)
		}
		if stub.OpenPITCount() != 0 {
			t.Fatalf("expected provided PITID to skip OpenPointInTime, got open=%d", stub.OpenPITCount())
		}
		meta := list.GetQueryMeta()
		if meta.DataSource != ElasticSearch || meta.Limit != 2 || meta.StartTime.IsZero() {
			t.Fatalf("expected refreshed meta after QueryPageWithPIT, got %+v", meta)
		}
	})
}

// --- 6. List.Explain 与 recoverListError（对应 list.go:227-233, 416-432） ---

func TestList_Explain(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("explain failed")

	tests := []struct {
		name      string
		opts      []QueryOption
		mockSetup func(ctx context.Context, m *MockQuerier[qbtest.TestEntity])
		wantSQL   string
		wantErr   error
	}{
		{
			name: "list_mode_omits_hooks_and_middlewares",
			opts: []QueryOption{WithStart(10), WithLimit(20), WithFields("id", "name")},
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(10)).Return(m)
				m.EXPECT().SetLimit(uint32(20)).Return(m)
				m.EXPECT().SetNeedTotal(true).Return(m)
				m.EXPECT().SetNeedPagination(true).Return(m)
				m.EXPECT().SetFields("id", "name").Return(m)
				// Explain 传 handleHookAndMiddleware=false，绝不调用 SetBeforeQueryHook/SetAfterQueryHook/Use
				m.EXPECT().Explain(ctx).Return("SELECT id, name FROM users LIMIT 20 OFFSET 10", nil)
			},
			wantSQL: "SELECT id, name FROM users LIMIT 20 OFFSET 10",
		},
		{
			name: "cursor_mode_forwards_cursor_fields_and_values",
			opts: []QueryOption{WithCursorField("id"), WithCursorValue(uint32(10)), WithLimit(20)},
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(uint32(0)).Return(m)
				m.EXPECT().SetLimit(uint32(20)).Return(m)
				m.EXPECT().SetNeedTotal(true).Return(m)
				m.EXPECT().SetNeedPagination(true).Return(m)
				m.EXPECT().SetCursorField("id").Return(m)
				m.EXPECT().SetCursorValue(uint32(10)).Return(m)
				m.EXPECT().Explain(ctx).Return("[CursorQuery] SELECT * FROM users ORDER BY id ASC LIMIT 20", nil)
			},
			wantSQL: "[CursorQuery] SELECT * FROM users ORDER BY id ASC LIMIT 20",
		},
		{
			name: "propagates_explain_error",
			mockSetup: func(ctx context.Context, m *MockQuerier[qbtest.TestEntity]) {
				m.EXPECT().SetStart(gomock.Any()).Return(m)
				m.EXPECT().SetLimit(gomock.Any()).Return(m)
				m.EXPECT().SetNeedTotal(gomock.Any()).Return(m)
				m.EXPECT().SetNeedPagination(gomock.Any()).Return(m)
				m.EXPECT().Explain(ctx).Return("", wantErr)
			},
			wantErr: wantErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			ctrl := gomock.NewController(t)
			m := NewMockQuerier[qbtest.TestEntity](ctrl)
			tt.mockSetup(ctx, m)

			list := NewList[qbtest.TestEntity]().SetQuerier(m)
			list.SetBeforeQueryHook(func(ctx context.Context) context.Context { return ctx })
			list.SetAfterQueryHook(func(context.Context, core.Result[qbtest.TestEntity], error) {})
			list.Use(qbtest.PassthroughMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())

			got, err := list.Explain(ctx, tt.opts...)
			if tt.wantErr != nil {
				qbtest.AssertErrorIs(t, err, tt.wantErr)
				return
			}
			qbtest.AssertNoError(t, err)
			if got != tt.wantSQL {
				t.Fatalf("Explain() = %q, want %q", got, tt.wantSQL)
			}
		})
	}

	t.Run("auto_creates_gorm_builder_and_returns_sql", func(t *testing.T) {
		t.Parallel()
		db, _ := newGormTestDB(t, nil, 0)
		list := NewList[GormTestEntity]().SetDataSource(Gorm)
		sql, err := list.Explain(t.Context(), WithData(NewDBProxyWithAdapters(NewGormAdapter(db))), WithLimit(5))
		qbtest.AssertNoError(t, err)
		if !strings.Contains(normalizeSQL(sql), "FROM gorm_test_entities") {
			t.Fatalf("expected GORM SQL for gorm_test_entities, got %q", sql)
		}
	})

	t.Run("recovers_panic_across_non_cursor_entrypoints", func(t *testing.T) {
		t.Parallel()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
		esData := NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))
		panicScope := func(Querier[qbtest.TestEntity]) { panic("scope boom") }

		if res, err := NewListWithData[qbtest.TestEntity](Gorm, data).SetScope(panicScope).Query(t.Context()); res != nil || err == nil || !strings.Contains(err.Error(), "query panic recovered") {
			t.Fatalf("Query expected recovered panic, got res=%v err=%v", res, err)
		}
		if res, err := NewListWithData[qbtest.TestEntity](Gorm, data).SetScope(panicScope).QueryPage(t.Context()); res != nil || err == nil || !strings.Contains(err.Error(), "query page panic recovered") {
			t.Fatalf("QueryPage expected recovered panic, got res=%v err=%v", res, err)
		}
		if res, err := NewListWithData[qbtest.TestEntity](ElasticSearch, esData).SetScope(panicScope).QueryPageWithPIT(t.Context(), WithESIndex("idx")); res != nil || err == nil || !strings.Contains(err.Error(), "query page with pit panic recovered") {
			t.Fatalf("QueryPageWithPIT expected recovered panic, got res=%v err=%v", res, err)
		}
		if sql, err := NewListWithData[qbtest.TestEntity](Gorm, data).SetScope(panicScope).Explain(t.Context()); sql != "" || err == nil || !strings.Contains(err.Error(), "explain panic recovered") {
			t.Fatalf("Explain expected recovered panic, got sql=%q err=%v", sql, err)
		}
	})
}
