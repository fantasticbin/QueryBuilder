package builder

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"gorm.io/gorm"
)

func TestLoadQueryOptionsAndEffectiveLimit(t *testing.T) {
	t.Parallel()

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		opts := LoadQueryOptions()
		if opts.GetStart() != defaultStart || opts.GetLimit() != defaultLimit ||
			opts.GetNeedTotal() != defaultNeedTotal || opts.GetNeedPagination() != defaultNeedPagination ||
			opts.GetTotalLimit() != 0 || opts.GetData() != nil ||
			len(opts.GetFields()) != 0 || len(opts.GetCursorFields()) != 0 || len(opts.GetCursorValues()) != 0 {
			t.Fatalf("unexpected default options: %+v", opts)
		}
	})

	t.Run("all_options_applied", func(t *testing.T) {
		t.Parallel()
		proxy := NewDBProxyWithAdapters()
		opts := LoadQueryOptions(
			WithData(proxy),
			WithStart(5),
			WithLimit(25),
			WithNeedTotal(false),
			WithTotalLimit(100),
			WithNeedPagination(false),
			WithFields("id", "name"),
			WithCursorField("-created_at", "id"),
			WithCursorValue(int64(10), uint32(2)),
			WithESIndex("users"),
			WithPITID("pit-abc"),
			WithPitKeepAlive(2*time.Minute),
		)
		if opts.GetData() != proxy || opts.GetStart() != 5 || opts.GetLimit() != 25 ||
			opts.GetNeedTotal() || opts.GetTotalLimit() != 100 || opts.GetNeedPagination() ||
			opts.esIndex != "users" || opts.pitID != "pit-abc" || opts.pitKeepAlive != 2*time.Minute {
			t.Fatalf("unexpected configured options: %+v", opts)
		}
		qbtest.AssertStringSliceEqual(t, opts.GetFields(), []string{"id", "name"})
		qbtest.AssertStringSliceEqual(t, opts.GetCursorFields(), []string{"-created_at", "id"})
		if len(opts.GetCursorValues()) != 2 || opts.GetCursorValues()[0] != int64(10) || opts.GetCursorValues()[1] != uint32(2) {
			t.Fatalf("unexpected cursor values: %v", opts.GetCursorValues())
		}
	})

	t.Run("effective_limit", func(t *testing.T) {
		t.Parallel()
		if got := effectiveLimit(0); got != defaultLimit {
			t.Fatalf("effectiveLimit(0) = %d, want %d", got, defaultLimit)
		}
		if got := effectiveLimit(50); got != 50 {
			t.Fatalf("effectiveLimit(50) = %d, want 50", got)
		}
	})
}

func TestBuilder_ValidateDataNotConfigured(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		build func() Querier[qbtest.TestEntity]
	}{
		{name: "gorm_nil_proxy", build: func() Querier[qbtest.TestEntity] { return NewGormBuilder[qbtest.TestEntity](nil) }},
		{name: "gorm_empty_proxy", build: func() Querier[qbtest.TestEntity] { return NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters()) }},
		{name: "gorm_nil_client", build: func() Querier[qbtest.TestEntity] {
			return NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(nil)))
		}},
		{name: "mongo_nil_proxy", build: func() Querier[qbtest.TestEntity] { return NewMongoBuilder[qbtest.TestEntity](nil) }},
		{name: "mongo_empty_proxy", build: func() Querier[qbtest.TestEntity] { return NewMongoBuilder[qbtest.TestEntity](NewDBProxyWithAdapters()) }},
		{name: "es_nil_proxy", build: func() Querier[qbtest.TestEntity] { return NewElasticSearchBuilder[qbtest.TestEntity](nil, "idx") }},
		{name: "es_empty_proxy", build: func() Querier[qbtest.TestEntity] {
			return NewElasticSearchBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(), "idx")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			_, err := tt.build().QueryList(ctx)
			qbtest.AssertErrorIs(t, err, ErrDataNotConfigured)

			_, err = tt.build().QueryPage(ctx)
			qbtest.AssertErrorIs(t, err, ErrDataNotConfigured)

			_, err = qbtest.CollectSeqErr(tt.build().QueryCursor(ctx))
			qbtest.AssertErrorIs(t, err, ErrDataNotConfigured)
		})
	}
}

func TestBuilder_ValidateLimit(t *testing.T) {
	t.Parallel()

	gormData := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
	mongoData := NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))
	esData := NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))

	shortCircuit := func(ctx context.Context, q Querier[qbtest.TestEntity], next func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
		if q.GetQueryMeta().IsCursorQuery {
			return &core.CursorPageResult[qbtest.TestEntity]{}, nil
		}
		return &core.ListResult[qbtest.TestEntity]{}, nil
	}

	factories := []struct {
		name  string
		build func() Querier[qbtest.TestEntity]
	}{
		{name: "gorm", build: func() Querier[qbtest.TestEntity] { return NewGormBuilder[qbtest.TestEntity](gormData) }},
		{name: "mongo", build: func() Querier[qbtest.TestEntity] { return NewMongoBuilder[qbtest.TestEntity](mongoData) }},
		{name: "es", build: func() Querier[qbtest.TestEntity] { return NewElasticSearchBuilder[qbtest.TestEntity](esData, "idx") }},
	}

	limits := []struct {
		name    string
		limit   uint32
		wantErr error
	}{
		{name: "zero_uses_default", limit: 0},
		{name: "min_valid_1", limit: 1},
		{name: "default_10", limit: defaultLimit},
		{name: "max_valid_5000", limit: maxLimit},
		{name: "exceeded_5001", limit: maxLimit + 1, wantErr: ErrLimitExceeded},
	}

	for _, f := range factories {
		for _, lc := range limits {
			t.Run(f.name+"/"+lc.name, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()

				qList := f.build().SetLimit(lc.limit).Use(shortCircuit)
				_, err := qList.QueryList(ctx)
				if lc.wantErr != nil {
					qbtest.AssertErrorIs(t, err, lc.wantErr)
				} else {
					qbtest.AssertNoError(t, err)
				}

				qCursor := f.build().SetLimit(lc.limit).SetCursorField("id").Use(shortCircuit)
				_, err = qbtest.CollectSeqErr(qCursor.QueryCursor(ctx))
				if lc.wantErr != nil {
					qbtest.AssertErrorIs(t, err, lc.wantErr)
				} else {
					qbtest.AssertNoError(t, err)
				}

				qPage := f.build().SetLimit(lc.limit).SetCursorField("id").Use(shortCircuit)
				_, err = qPage.QueryPage(ctx)
				if lc.wantErr != nil {
					qbtest.AssertErrorIs(t, err, lc.wantErr)
				} else {
					qbtest.AssertNoError(t, err)
				}
			})
		}
	}
}

func TestBuilder_ValidateCursorValues(t *testing.T) {
	t.Parallel()

	gormData := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
	mongoData := NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))
	esData := NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))

	shortCircuitPage := func(ctx context.Context, q Querier[qbtest.TestEntity], next func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
		return &core.CursorPageResult[qbtest.TestEntity]{}, nil
	}

	tests := []struct {
		name    string
		build   func() Querier[qbtest.TestEntity]
		wantErr error
	}{
		{
			name: "gorm_mismatch_2_fields_1_value",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorField("id", "name").SetCursorValue("only_one")
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "mongo_mismatch_2_fields_1_value",
			build: func() Querier[qbtest.TestEntity] {
				return NewMongoBuilder[qbtest.TestEntity](mongoData).SetCursorField("id", "name").SetCursorValue("only_one")
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "es_mismatch_2_fields_1_value",
			build: func() Querier[qbtest.TestEntity] {
				return NewElasticSearchBuilder[qbtest.TestEntity](esData, "idx").SetCursorField("id", "name").SetCursorValue("only_one")
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "no_cursor_fields_auto_default_rejects_2_values",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorValue(uint32(1), uint32(2))
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "start_with_multi_field_cursor_mismatch",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorField("id", "name").SetStart(10)
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "gorm_aux_sort_extra_value_strictly_rejected",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).
					SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("name ASC") }).
					SetCursorField("id").
					SetCursorValue(uint32(1), "Alice")
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "mongo_aux_sort_extra_value_strictly_rejected",
			build: func() Querier[qbtest.TestEntity] {
				return NewMongoBuilder[qbtest.TestEntity](mongoData).
					SetSort(bson.D{{Key: "name", Value: 1}}).
					SetCursorField("id").
					SetCursorValue(uint32(1), "Alice")
			},
			wantErr: ErrCursorMismatch,
		},
		{
			name: "valid_empty_cursor_values",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorField("id", "name").Use(shortCircuitPage)
			},
		},
		{
			name: "valid_auto_default_field_with_single_value",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorValue(uint32(1)).Use(shortCircuitPage)
			},
		},
		{
			name: "valid_length_match_multi_field",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorField("id", "name").SetCursorValue(uint32(1), "Alice").Use(shortCircuitPage)
			},
		},
		{
			name: "valid_start_with_single_cursor_field",
			build: func() Querier[qbtest.TestEntity] {
				return NewGormBuilder[qbtest.TestEntity](gormData).SetCursorField("id").SetStart(10).Use(shortCircuitPage)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			_, pageErr := tt.build().QueryPage(ctx)
			_, cursorErr := qbtest.CollectSeqErr(tt.build().QueryCursor(ctx))

			if tt.wantErr != nil {
				qbtest.AssertErrorIs(t, pageErr, tt.wantErr)
				qbtest.AssertErrorIs(t, cursorErr, tt.wantErr)
				return
			}
			qbtest.AssertNoError(t, pageErr)
			qbtest.AssertNoError(t, cursorErr)
		})
	}

	t.Run("query_list_ignores_cursor_mismatch", func(t *testing.T) {
		t.Parallel()
		g := NewGormBuilder[qbtest.TestEntity](gormData)
		g.SetCursorValue("v1", "v2").Use(qbtest.EmptyListMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
		_, err := g.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
	})
}

func TestSanitizeFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   []string
		want    []string
		wantNil bool
	}{
		{name: "nil_input", input: nil, wantNil: true},
		{name: "empty_slice", input: []string{}, wantNil: true},
		{name: "all_empty_strings", input: []string{"", "", ""}, wantNil: true},
		{name: "filter_empty_preserve_order", input: []string{"id", "", "name", "", "age"}, want: []string{"id", "name", "age"}},
		{name: "deduplicate_preserve_order", input: []string{"id", "name", "id", "age", "name"}, want: []string{"id", "name", "age"}},
		{name: "filter_and_deduplicate", input: []string{"", "id", "name", "", "id"}, want: []string{"id", "name"}},
		{name: "normal_unchanged", input: []string{"id", "name", "age"}, want: []string{"id", "name", "age"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := sanitizeFields(tt.input)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %v", got)
				}
				return
			}
			qbtest.AssertStringSliceEqual(t, got, tt.want)
		})
	}

	t.Run("applied_during_query_execution", func(t *testing.T) {
		t.Parallel()
		var observed []string
		g := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		g.SetFields("", "id", "name", "id", "").Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			observed = q.GetQueryMeta().Fields
			return &core.ListResult[qbtest.TestEntity]{}, nil
		})
		_, err := g.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertStringSliceEqual(t, observed, []string{"id", "name"})
	})
}

func TestValidateFieldNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		fields  []string
		wantErr bool
	}{
		{name: "simple_and_underscore", fields: []string{"id", "_id", "created_at", "user_2"}},
		{name: "dotted_paths", fields: []string{"profile.name", "meta.author.user_id"}},
		{name: "sql_injection", fields: []string{"id", "name; drop table users"}, wantErr: true},
		{name: "leading_digit", fields: []string{"1id"}, wantErr: true},
		{name: "space_in_name", fields: []string{"id desc"}, wantErr: true},
		{name: "consecutive_dots", fields: []string{"a..b"}, wantErr: true},
		{name: "trailing_dot", fields: []string{"a."}, wantErr: true},
		{name: "wildcard_star", fields: []string{"*"}, wantErr: true},
		{name: "backtick_and_func", fields: []string{"`id`", "count(*)"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateFieldNames(tt.fields)
			if tt.wantErr {
				qbtest.AssertErrorIs(t, err, ErrInvalidField)
				return
			}
			qbtest.AssertNoError(t, err)
		})
	}

	t.Run("multiple_invalid_fields_joined", func(t *testing.T) {
		t.Parallel()
		err := validateFieldNames([]string{"bad 1", "good", "bad;2"})
		qbtest.AssertErrorIs(t, err, ErrInvalidField)
		type multiUnwrapper interface{ Unwrap() []error }
		joined, ok := err.(multiUnwrapper)
		if !ok || len(joined.Unwrap()) != 2 {
			t.Fatalf("expected 2 joined ErrInvalidField errors, got %v", err)
		}
	})

	t.Run("rejected_by_query_list", func(t *testing.T) {
		t.Parallel()
		g := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		g.SetFields("id", "name; drop table users")
		_, err := g.QueryList(t.Context())
		qbtest.AssertErrorIs(t, err, ErrInvalidField)
	})
}

func TestBuilder_GetQueryMetaAndModeMapping(t *testing.T) {
	t.Parallel()

	t.Run("mode_mapping", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			mode     queryMode
			isCursor bool
			isPage   bool
			isPIT    bool
			modeName string
		}{
			{name: "list", mode: queryModeList, modeName: "list"},
			{name: "cursor", mode: queryModeCursor, isCursor: true, modeName: "cursor"},
			{name: "cursor_page", mode: queryModeCursorPage, isCursor: true, isPage: true, modeName: "cursor_page"},
			{name: "pit_cursor", mode: queryModePITCursor, isCursor: true, isPage: true, isPIT: true, modeName: "pit_cursor"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				b := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(nil)))
				b.beginQueryMode(tc.mode)
				meta := b.GetQueryMeta()
				if meta.IsCursorQuery != tc.isCursor || meta.IsPageQuery != tc.isPage || meta.IsPITQuery != tc.isPIT || meta.QueryMode() != tc.modeName {
					t.Fatalf("mode %v => meta(cursor=%v,page=%v,pit=%v,mode=%q), want (%v,%v,%v,%q)",
						tc.mode, meta.IsCursorQuery, meta.IsPageQuery, meta.IsPITQuery, meta.QueryMode(),
						tc.isCursor, tc.isPage, tc.isPIT, tc.modeName)
				}
			})
		}
	})

	t.Run("cursor_overlay_and_restore", func(t *testing.T) {
		t.Parallel()
		b := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(nil)))
		b.SetCursorValue(uint32(1))
		if got := b.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(1) {
			t.Fatalf("configured cursor: %v", got)
		}

		b.OverlayCursorValues([]any{uint32(9)})
		if got := b.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(9) {
			t.Fatalf("overlay cursor: %v", got)
		}

		cloned := b.Clone()
		if got := cloned.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(1) {
			t.Fatalf("clone should keep configured cursor, got %v", got)
		}

		b.finishCursorQuery()
		if got := b.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(1) {
			t.Fatalf("finishCursorQuery should drop overlay, got %v", got)
		}
	})

	t.Run("distinguishes_query_cursor_and_query_page_and_restores_flags", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

		var pageMeta core.QueryMeta
		bPage := NewGormBuilder[qbtest.TestEntity](data)
		bPage.SetCursorField("id").Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			pageMeta = q.GetQueryMeta()
			return &core.CursorPageResult[qbtest.TestEntity]{Items: []*qbtest.TestEntity{{ID: 1}}, HasMore: true, NextCursorValues: []any{1}}, nil
		})
		_, err := bPage.QueryPage(ctx)
		qbtest.AssertNoError(t, err)
		if !pageMeta.IsCursorQuery || !pageMeta.IsPageQuery || pageMeta.QueryMode() != "cursor_page" {
			t.Fatalf("unexpected QueryPage meta: %+v mode=%s", pageMeta, pageMeta.QueryMode())
		}
		if after := bPage.GetQueryMeta(); after.IsCursorQuery || after.IsPageQuery || len(after.CursorFields) != 1 || after.CursorFields[0] != "id" {
			t.Fatalf("expected QueryPage to restore flags while keeping explicit cursor fields: %+v", after)
		}

		var cursorMeta core.QueryMeta
		bCursor := NewGormBuilder[qbtest.TestEntity](data)
		bCursor.SetCursorField("id").Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			cursorMeta = q.GetQueryMeta()
			return &core.CursorPageResult[qbtest.TestEntity]{Items: []*qbtest.TestEntity{{ID: 1}}}, nil
		})
		_, err = qbtest.CollectSeqErr(bCursor.QueryCursor(ctx))
		qbtest.AssertNoError(t, err)
		if !cursorMeta.IsCursorQuery || cursorMeta.IsPageQuery || cursorMeta.QueryMode() != "cursor" {
			t.Fatalf("unexpected QueryCursor meta: %+v mode=%s", cursorMeta, cursorMeta.QueryMode())
		}
	})
}

func TestBuilder_Clone_StateAndMiddlewareIsolation(t *testing.T) {
	t.Parallel()

	t.Run("config_and_slices_isolated", func(t *testing.T) {
		t.Parallel()
		orig := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		orig.SetStart(10).
			SetLimit(20).
			SetNeedTotal(true).
			SetTotalLimit(1000).
			SetNeedPagination(true).
			SetFields("id", "name").
			SetCursorField("created_at", "id").
			SetCursorValue(int64(100), uint32(1))

		cloned := orig.Clone()
		cloned.SetStart(50).
			SetLimit(100).
			SetNeedTotal(false).
			SetTotalLimit(500).
			SetNeedPagination(false).
			SetFields("age").
			SetCursorField("id").
			SetCursorValue(uint32(99))

		origMeta := orig.GetQueryMeta()
		if origMeta.Start != 10 || origMeta.Limit != 20 || !origMeta.NeedTotal || origMeta.TotalLimit != 1000 || !origMeta.NeedPagination {
			t.Fatalf("original config mutated: %+v", origMeta)
		}
		qbtest.AssertStringSliceEqual(t, origMeta.Fields, []string{"id", "name"})
		qbtest.AssertStringSliceEqual(t, origMeta.CursorFields, []string{"created_at", "id"})
		if len(origMeta.CursorValues) != 2 || origMeta.CursorValues[0] != int64(100) || origMeta.CursorValues[1] != uint32(1) {
			t.Fatalf("original cursorValues mutated: %v", origMeta.CursorValues)
		}

		clonedMeta := cloned.GetQueryMeta()
		if clonedMeta.Start != 50 || clonedMeta.Limit != 100 || clonedMeta.NeedTotal || clonedMeta.TotalLimit != 500 || clonedMeta.NeedPagination {
			t.Fatalf("cloned config unexpected: %+v", clonedMeta)
		}
		qbtest.AssertStringSliceEqual(t, clonedMeta.Fields, []string{"age"})
		qbtest.AssertStringSliceEqual(t, clonedMeta.CursorFields, []string{"id"})
		if len(clonedMeta.CursorValues) != 1 || clonedMeta.CursorValues[0] != uint32(99) {
			t.Fatalf("cloned cursorValues unexpected: %v", clonedMeta.CursorValues)
		}
	})

	t.Run("middleware_slice_backing_array_isolated", func(t *testing.T) {
		t.Parallel()
		// 预先加入 3 个中间件使 slice 处于 len=3, cap=4 的有剩余容量状态，
		// 若 Clone 未做深拷贝，两个副本分别 append 会覆盖同一底层数组槽位。
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
		orig := NewGormBuilder[qbtest.TestEntity](data)
		recordTag := func(tags *[]string, tag string) Middleware[qbtest.TestEntity] {
			return func(ctx context.Context, q Querier[qbtest.TestEntity], next func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
				*tags = append(*tags, tag)
				return next(ctx)
			}
		}
		for _, tag := range []string{"base1", "base2", "base3"} {
			orig.Use(qbtest.PassthroughMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
			_ = tag
		}

		var tagsA, tagsB []string
		cloneA := orig.Clone()
		cloneB := orig.Clone()
		cloneA.Use(recordTag(&tagsA, "branchA")).Use(qbtest.EmptyListMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
		cloneB.Use(recordTag(&tagsB, "branchB")).Use(qbtest.EmptyListMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())

		_, err := cloneA.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		_, err = cloneB.QueryList(t.Context())
		qbtest.AssertNoError(t, err)

		qbtest.AssertStringSliceEqual(t, tagsA, []string{"branchA"})
		qbtest.AssertStringSliceEqual(t, tagsB, []string{"branchB"})
	})

	t.Run("resets_cursor_runtime_state_and_preserves_explicit_fields", func(t *testing.T) {
		t.Parallel()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

		// 场景 1：自动注入的游标字段、活动标记、overlay 和 queryMode 全部重置
		b := NewGormBuilder[qbtest.TestEntity](data)
		b.SetCursorValue(uint32(10))
		b.flags.set(cursorCfgActive)
		b.beginQueryMode(queryModePITCursor)
		qbtest.AssertNoError(t, b.ensureDefaultCursorField())
		b.OverlayCursorValues([]any{uint32(99)})

		cloned := b.Clone()
		meta := cloned.GetQueryMeta()
		if meta.IsCursorQuery || meta.IsPageQuery || meta.IsPITQuery {
			t.Fatalf("cloned builder should reset queryMode, got %+v", meta)
		}
		if len(meta.CursorFields) != 0 {
			t.Fatalf("cloned builder should drop auto-injected cursor fields, got %v", meta.CursorFields)
		}
		if len(meta.CursorValues) != 1 || meta.CursorValues[0] != uint32(10) {
			t.Fatalf("cloned builder should keep configured cursor values, got %v", meta.CursorValues)
		}
		// cloned 不继承活动锁，可以正常执行查询
		cloned.Use(qbtest.EmptyListMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]())
		_, err := cloned.QueryList(t.Context())
		qbtest.AssertNoError(t, err)

		// 原 builder 运行态保持完好
		origMeta := b.GetQueryMeta()
		if !origMeta.IsCursorQuery || !origMeta.IsPageQuery || !origMeta.IsPITQuery {
			t.Fatalf("original builder mode should remain intact, got %+v", origMeta)
		}

		// 场景 2：显式配置的游标字段在 Clone 后保留
		b2 := NewGormBuilder[qbtest.TestEntity](data)
		b2.SetCursorField("-created_at", "id")
		b2.flags.set(cursorCfgActive)
		b2.beginQueryMode(queryModeCursor)

		cloned2 := b2.Clone()
		meta2 := cloned2.GetQueryMeta()
		if meta2.IsCursorQuery {
			t.Fatalf("cloned2 should reset mode, got %+v", meta2)
		}
		qbtest.AssertStringSliceEqual(t, meta2.CursorFields, []string{"-created_at", "id"})
	})
}

func TestBuilder_Clone_ConcurrentSafety(t *testing.T) {
	t.Parallel()

	gormBase := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
	gormBase.SetLimit(10).SetFields("id", "name")

	mongoBase := NewMongoBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))).
		SetFilter(MongoFilter{{Key: "status", Value: "active"}}).
		SetSort(MongoSort{{Key: "id", Value: 1}})
	mongoBase.SetLimit(10).SetFields("id", "name")

	esBase := NewElasticSearchBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{})), "idx").
		SetFilter(elastic.NewMatchAllQuery()).
		SetSort(elastic.NewFieldSort("id").Asc())
	esBase.SetLimit(10).SetFields("id", "name")

	backends := []struct {
		name  string
		clone func() Querier[qbtest.TestEntity]
	}{
		{name: "gorm", clone: func() Querier[qbtest.TestEntity] { return gormBase.Clone() }},
		{name: "mongo", clone: func() Querier[qbtest.TestEntity] { return mongoBase.Clone() }},
		{name: "elasticsearch", clone: func() Querier[qbtest.TestEntity] { return esBase.Clone() }},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var wg sync.WaitGroup
			for i := range 20 {
				wg.Go(func() {
					wantLimit := uint32(i + 1)
					cloned := backend.clone()
					cloned.SetStart(uint32(i * 10)).
						SetLimit(wantLimit).
						Use(func(
							ctx context.Context,
							q Querier[qbtest.TestEntity],
							next func(context.Context) (core.Result[qbtest.TestEntity], error),
						) (core.Result[qbtest.TestEntity], error) {
							if got := q.GetQueryMeta().Limit; got != wantLimit {
								t.Errorf("goroutine %d: expected limit %d, got %d", i, wantLimit, got)
							}
							return &core.ListResult[qbtest.TestEntity]{
								Items: []*qbtest.TestEntity{{ID: uint32(i)}},
								Total: 1,
							}, nil
						})

					res, err := cloned.QueryList(ctx)
					if err != nil {
						t.Errorf("goroutine %d unexpected error: %v", i, err)
						return
					}
					if res.Total != 1 || len(res.Items) != 1 || res.Items[0].ID != uint32(i) {
						t.Errorf("goroutine %d unexpected result: %+v", i, res)
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestBuilder_QueryCursor_LazyAndReiteration(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	t.Run("lazy_does_not_pollute_builder_when_uniterated", func(t *testing.T) {
		t.Parallel()
		var beforeCalls, afterCalls int
		b := NewGormBuilder[qbtest.TestEntity](data)
		b.SetLimit(2).
			SetNeedPagination(false).
			SetBeforeQueryHook(func(ctx context.Context) context.Context {
				beforeCalls++
				return ctx
			}).
			SetAfterQueryHook(func(ctx context.Context, result core.Result[qbtest.TestEntity], err error) {
				afterCalls++
			})

		_ = b.QueryCursor(t.Context())

		if beforeCalls != 0 || afterCalls != 0 {
			t.Fatalf("uniterated cursor seq must not trigger hooks, got before=%d after=%d", beforeCalls, afterCalls)
		}
		meta := b.GetQueryMeta()
		if meta.IsCursorQuery || meta.IsPageQuery || len(meta.CursorFields) != 0 || !meta.StartTime.IsZero() {
			t.Fatalf("uniterated cursor seq must not pollute builder meta: %+v", meta)
		}
	})

	t.Run("safe_reiteration", func(t *testing.T) {
		t.Parallel()
		var beforeCalls, afterCalls int
		var seenCursors [][]any

		b := NewGormBuilder[qbtest.TestEntity](data)
		b.SetLimit(2).
			SetNeedPagination(false).
			SetNeedTotal(true).
			SetBeforeQueryHook(func(ctx context.Context) context.Context {
				beforeCalls++
				return ctx
			}).
			SetAfterQueryHook(func(ctx context.Context, result core.Result[qbtest.TestEntity], err error) {
				afterCalls++
			}).
			Use(func(ctx context.Context, q Querier[qbtest.TestEntity], next func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
				meta := q.GetQueryMeta()
				if !meta.IsCursorQuery || meta.IsPageQuery {
					t.Fatalf("unexpected query mode during iteration: %+v", meta)
				}
				qbtest.AssertStringSliceEqual(t, meta.CursorFields, []string{"id"})
				seenCursors = append(seenCursors, append([]any(nil), meta.CursorValues...))
				if len(meta.CursorValues) == 0 {
					return &core.CursorPageResult[qbtest.TestEntity]{
						Items:            []*qbtest.TestEntity{{ID: 1}, {ID: 2}},
						Total:            3,
						NextCursorValues: []any{uint32(2)},
					}, nil
				}
				return &core.CursorPageResult[qbtest.TestEntity]{
					Items:            []*qbtest.TestEntity{{ID: 3}},
					Total:            0,
					NextCursorValues: []any{uint32(3)},
				}, nil
			})

		seq := b.QueryCursor(t.Context())
		for pass := range 2 {
			items, err := qbtest.CollectSeqErr(seq)
			qbtest.AssertNoError(t, err)
			ids := make([]uint32, 0, len(items))
			for _, it := range items {
				ids = append(ids, it.ID)
			}
			if !slices.Equal(ids, []uint32{1, 2, 3}) {
				t.Fatalf("pass %d expected [1 2 3], got %v", pass+1, ids)
			}
			meta := b.GetQueryMeta()
			if meta.IsCursorQuery || len(meta.CursorFields) != 0 || meta.CursorValues != nil {
				t.Fatalf("pass %d expected clean builder meta after iteration, got %+v", pass+1, meta)
			}
		}

		if beforeCalls != 2 || afterCalls != 4 {
			t.Fatalf("expected before=2 after=4 across 2 passes, got before=%d after=%d", beforeCalls, afterCalls)
		}
		if len(seenCursors) != 4 || len(seenCursors[0]) != 0 || seenCursors[1][0] != uint32(2) || len(seenCursors[2]) != 0 || seenCursors[3][0] != uint32(2) {
			t.Fatalf("unexpected cursor progression across 2 passes: %v", seenCursors)
		}
	})
}

func TestBuilder_OpenCursor_SingleActiveCursor(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	newTwoPageBuilder := func() *GormBuilder[qbtest.TestEntity] {
		b := NewGormBuilder[qbtest.TestEntity](data)
		b.SetLimit(2).
			SetNeedPagination(false).
			Use(func(ctx context.Context, q Querier[qbtest.TestEntity], next func(context.Context) (core.Result[qbtest.TestEntity], error)) (core.Result[qbtest.TestEntity], error) {
				meta := q.GetQueryMeta()
				qbtest.AssertStringSliceEqual(t, meta.CursorFields, []string{"id"})
				if len(meta.CursorValues) == 0 {
					return &core.CursorPageResult[qbtest.TestEntity]{
						Items:            []*qbtest.TestEntity{{ID: 1}, {ID: 2}},
						NextCursorValues: []any{uint32(2)},
					}, nil
				}
				return &core.CursorPageResult[qbtest.TestEntity]{
					Items:            []*qbtest.TestEntity{{ID: 3}},
					NextCursorValues: []any{uint32(3)},
				}, nil
			})
		return b
	}

	t.Run("rejects_reentrant_and_interleaved_queries_without_corrupting_active_cursor", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		b := newTwoPageBuilder()

		cur1, err := b.OpenCursor(ctx)
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur1.Close() }()

		if !cur1.Next() || cur1.Item().ID != 1 {
			t.Fatalf("expected cur1 first item ID=1, got %v", cur1.Item())
		}

		cur2, err := b.OpenCursor(ctx)
		if cur2 != nil {
			t.Fatalf("expected nil cursor, got %v", cur2)
		}
		qbtest.AssertErrorIs(t, err, ErrCursorAlreadyActive)

		_, nestedErr := qbtest.CollectSeqErr(b.QueryCursor(ctx))
		qbtest.AssertErrorIs(t, nestedErr, ErrCursorAlreadyActive)

		if res, err := b.QueryList(ctx); res != nil {
			t.Fatalf("expected nil result, got %v", res)
		} else {
			qbtest.AssertErrorIs(t, err, ErrCursorAlreadyActive)
		}

		if res, err := b.QueryPage(ctx); res != nil {
			t.Fatalf("expected nil result, got %v", res)
		} else {
			qbtest.AssertErrorIs(t, err, ErrCursorAlreadyActive)
		}

		// Clone 副本不继承活动锁，可独立打开游标
		clonedCur, err := b.Clone().OpenCursor(ctx)
		qbtest.AssertNoError(t, err)
		qbtest.AssertNoError(t, clonedCur.Close())

		// 原游标未受破坏，可继续消费完所有批次
		got := []uint32{cur1.Item().ID}
		for cur1.Next() {
			got = append(got, cur1.Item().ID)
		}
		qbtest.AssertNoError(t, cur1.Err())
		if !slices.Equal(got, []uint32{1, 2, 3}) {
			t.Fatalf("expected cur1 to finish [1 2 3], got %v", got)
		}
	})

	t.Run("reopen_allowed_after_eof_and_after_explicit_close", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		b := newTwoPageBuilder()

		cur1, err := b.OpenCursor(ctx)
		qbtest.AssertNoError(t, err)
		for cur1.Next() {
		}
		qbtest.AssertNoError(t, cur1.Err())

		cur2, err := b.OpenCursor(ctx)
		qbtest.AssertNoError(t, err)
		qbtest.AssertNoError(t, cur2.Close())

		cur3, err := b.OpenCursor(ctx)
		qbtest.AssertNoError(t, err)
		qbtest.AssertNoError(t, cur3.Close())
	})
}
