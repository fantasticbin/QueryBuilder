//go:build integration

// MongoDB 常规查询（不含 agg）真实集成测试，需要可访问的 MongoDB 实例
// 未设置 MONGO_URI 时自动跳过；已设置但连不上时失败；每次运行创建独立库/集合并在结束后删除
// 运行: MONGO_URI=mongodb://127.0.0.1:27017 go test -tags integration -race -v -run TestMongoIntegration ./test
package test_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	builder "github.com/fantasticbin/QueryBuilder/v2"
	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type mongoEnv struct {
	client *mongo.Client
	coll   *mongo.Collection
	data   *core.DBProxy
	dbName string
	docs   []qbtest.IntegrationDoc
}

func setupMongo(t *testing.T) *mongoEnv {
	t.Helper()
	client, db, dbName := qbtest.ConnectMongoDatabase(t, "qb_it")
	coll := db.Collection("docs")

	docs := qbtest.MakeIntegrationDocs()
	raw := make([]any, len(docs))
	for i := range docs {
		raw[i] = docs[i]
	}
	if _, err := coll.InsertMany(t.Context(), raw); err != nil {
		t.Fatalf("InsertMany: %v", err)
	}
	if _, err := coll.Indexes().CreateOne(t.Context(), mongo.IndexModel{Keys: bson.D{{Key: "id", Value: 1}}}); err != nil {
		t.Fatalf("CreateOne index on id: %v", err)
	}

	return &mongoEnv{
		client: client,
		coll:   coll,
		data:   builder.NewDBProxyWithAdapters(builder.NewMongoAdapter(coll)),
		dbName: dbName,
		docs:   docs,
	}
}

func (e *mongoEnv) b() *builder.MongoBuilder[qbtest.IntegrationDoc] {
	return builder.NewMongoBuilder[qbtest.IntegrationDoc](e.data)
}

func (e *mongoEnv) doc(id int) qbtest.IntegrationDoc { return e.docs[id-1] }

func byMongoIDAsc() builder.MongoSort { return bson.D{{Key: "id", Value: 1}} }

func TestMongoIntegration(t *testing.T) {
	env := setupMongo(t)

	testMongoListAndSort(t, env)
	testMongoPaginationAndTotal(t, env)
	testMongoFieldsAndErrors(t, env)
	testMongoListAPIAndMiddleware(t, env)
	testMongoCursorAndPage(t, env)
	testMongoAuxSort(t, env)
}

func testMongoListAndSort(t *testing.T, env *mongoEnv) {
	listCases := []struct {
		name      string
		filter    bson.D
		pred      func(qbtest.IntegrationDoc) bool
		wantEmpty bool
	}{
		{"MatchAll_nil", nil, func(qbtest.IntegrationDoc) bool { return true }, false},
		{"MatchAll_empty", bson.D{}, func(qbtest.IntegrationDoc) bool { return true }, false},
		{"Eq", bson.D{{Key: "city", Value: "beijing"}}, func(d qbtest.IntegrationDoc) bool { return d.City == "beijing" }, false},
		{"Nested_and_or", bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "$and", Value: bson.A{
				bson.D{{Key: "status", Value: "inactive"}},
				bson.D{{Key: "tags", Value: "vip"}},
			}}},
			bson.D{{Key: "age", Value: bson.D{{Key: "$lte", Value: 20}}}},
		}}}, func(d qbtest.IntegrationDoc) bool {
			return (d.Status == "inactive" && slices.Contains(d.Tags, "vip")) || d.Age <= 20
		}, false},
		{"Regex_bio", bson.D{{Key: "bio", Value: bson.D{{Key: "$regex", Value: "mongodb"}}}},
			func(d qbtest.IntegrationDoc) bool { return strings.Contains(d.Bio, "mongodb") }, false},
		{"Empty_no_match", bson.D{{Key: "city", Value: "nowhere"}}, func(qbtest.IntegrationDoc) bool { return false }, true},
	}

	for _, tc := range listCases {
		t.Run("List/"+tc.name, func(t *testing.T) {
			t.Parallel()
			b := env.b()
			if tc.filter != nil {
				b.SetFilter(tc.filter)
			}
			b.SetSort(byMongoIDAsc()).SetLimit(100)
			res, err := b.QueryList(t.Context())
			qbtest.AssertNoError(t, err)
			want := qbtest.ExpectDocIDs(env.docs, tc.pred)
			if !tc.wantEmpty && len(want) == 0 {
				t.Fatal("bad fixture: empty expectation")
			}
			qbtest.AssertDocIDs(t, res.Items, want)
			qbtest.AssertDocTotal(t, res.Total, int64(len(want)))
			for _, it := range res.Items {
				if exp := env.doc(it.ID); !qbtest.EqualIntegrationDoc(*it, exp) {
					t.Fatalf("doc %d mismatch want=%+v got=%+v", it.ID, exp, *it)
				}
			}
		})
	}

	t.Run("Sort/id_desc", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetSort(bson.D{{Key: "id", Value: -1}}).SetLimit(5).QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, []int{25, 24, 23, 22, 21})
		qbtest.AssertDocTotal(t, res.Total, 25)
	})
	t.Run("Sort/multi_city_asc_age_desc", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetSort(bson.D{{Key: "city", Value: 1}, {Key: "age", Value: -1}}).SetLimit(100).QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		want := qbtest.OrderDocIDs(env.docs, func(a, b qbtest.IntegrationDoc) bool {
			if a.City != b.City {
				return a.City < b.City
			}
			return a.Age > b.Age
		})
		qbtest.AssertDocIDs(t, res.Items, want)
	})
}

func testMongoPaginationAndTotal(t *testing.T, env *mongoEnv) {
	cases := []struct {
		name      string
		configure func(*builder.MongoBuilder[qbtest.IntegrationDoc])
		wantIDs   []int
		wantTotal int64
	}{
		{"Page/default_limit_10", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) { b.SetSort(byMongoIDAsc()) }, qbtest.IDRange(1, 10), 25},
		{"Page/from10_size5", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byMongoIDAsc()).SetStart(10).SetLimit(5)
		}, qbtest.IDRange(11, 15), 25},
		{"Page/last_partial_page", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byMongoIDAsc()).SetStart(20).SetLimit(10)
		}, qbtest.IDRange(21, 25), 25},
		{"Page/start_beyond_total", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byMongoIDAsc()).SetStart(100).SetLimit(10)
		}, nil, 25},
		{"Page/limit0_uses_default", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) { b.SetSort(byMongoIDAsc()).SetLimit(0) }, qbtest.IDRange(1, 10), 25},
		{"Page/NeedPagination_false_returns_all", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byMongoIDAsc()).SetNeedPagination(false)
		}, qbtest.IDRange(1, 25), 25},
		{"Total/NeedTotal_false", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byMongoIDAsc()).SetLimit(5).SetNeedTotal(false)
		}, qbtest.IDRange(1, 5), 0},
		{"Total/TotalLimit_capped", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byMongoIDAsc()).SetLimit(3).SetTotalLimit(7)
		}, qbtest.IDRange(1, 3), 7},
		{"Total/TotalLimit_above_actual", func(b *builder.MongoBuilder[qbtest.IntegrationDoc]) {
			b.SetFilter(bson.D{{Key: "city", Value: "beijing"}}).SetSort(byMongoIDAsc()).SetTotalLimit(1000)
		}, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == "beijing" }), 8},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := env.b()
			tc.configure(b)
			res, err := b.QueryList(t.Context())
			qbtest.AssertNoError(t, err)
			qbtest.AssertDocIDs(t, res.Items, tc.wantIDs)
			qbtest.AssertDocTotal(t, res.Total, tc.wantTotal)
		})
	}
}

func testMongoFieldsAndErrors(t *testing.T, env *mongoEnv) {
	t.Run("Fields/id_name_only", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetSort(byMongoIDAsc()).SetLimit(3).SetFields("id", "name").QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		for _, it := range res.Items {
			want := qbtest.IntegrationDoc{ID: it.ID, Name: env.doc(it.ID).Name}
			if !qbtest.EqualIntegrationDoc(*it, want) {
				t.Fatalf("projection leaked fields: %+v", *it)
			}
		}
		qbtest.AssertDocIDs(t, res.Items, []int{1, 2, 3})
	})
	t.Run("Fields/dedupe_and_empty", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetSort(byMongoIDAsc()).SetLimit(1).SetFields("city", "", "city", "id").QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if got := *res.Items[0]; got.ID != 1 || got.City != env.doc(1).City || got.Name != "" {
			t.Fatalf("unexpected projection %+v", got)
		}
	})
	t.Run("Err/bad_filter_unknown_operator", func(t *testing.T) {
		t.Parallel()
		_, err := env.b().SetFilter(bson.D{{Key: "age", Value: bson.D{{Key: "$notARealOp", Value: 1}}}}).QueryList(t.Context())
		if err == nil {
			t.Fatal("expected mongo filter error")
		}
	})
	t.Run("Err/context_canceled", func(t *testing.T) {
		t.Parallel()
		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := env.b().QueryList(cctx)
		qbtest.AssertErrorIs(t, err, context.Canceled)
	})
}

func testMongoListAPIAndMiddleware(t *testing.T, env *mongoEnv) {
	t.Run("ListAPI/Scope_and_options", func(t *testing.T) {
		t.Parallel()
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.MongoDB).
			SetScope(builder.NewMongoScope[qbtest.IntegrationDoc](
				bson.D{{Key: "status", Value: "active"}},
				bson.D{{Key: "id", Value: -1}},
			))
		res, err := l.Query(t.Context(),
			builder.WithData(env.data),
			builder.WithStart(2), builder.WithLimit(3), builder.WithFields("id", "status"))
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, []int{21, 19, 17})
		qbtest.AssertDocTotal(t, res.Total, 13)
		if res.Items[0].Name != "" || res.Items[0].Status != "active" {
			t.Fatalf("projection via WithFields not applied: %+v", *res.Items[0])
		}
		meta := l.GetQueryMeta()
		if meta.DataSource != builder.MongoDB || meta.Start != 2 || meta.Limit != 3 {
			t.Fatalf("unexpected meta %+v", meta)
		}
	})
	t.Run("Hooks_and_Middleware", func(t *testing.T) {
		t.Parallel()
		var before, after, mw int
		var hookTotal int64
		b := env.b().SetFilter(bson.D{{Key: "city", Value: "shenzhen"}}).SetSort(byMongoIDAsc())
		b.SetBeforeQueryHook(func(c context.Context) context.Context { before++; return c })
		b.SetAfterQueryHook(func(c context.Context, r core.Result[qbtest.IntegrationDoc], err error) {
			after++
			hookTotal = r.GetTotal()
		})
		b.Use(func(c context.Context, q builder.Querier[qbtest.IntegrationDoc], next func(context.Context) (core.Result[qbtest.IntegrationDoc], error)) (core.Result[qbtest.IntegrationDoc], error) {
			mw++
			if q.GetQueryMeta().DataSource != builder.MongoDB {
				t.Errorf("bad meta in middleware")
			}
			return next(c)
		})
		res, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		want := qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == "shenzhen" })
		qbtest.AssertDocIDs(t, res.Items, want)
		if before != 1 || after != 1 || mw != 1 || hookTotal != int64(len(want)) {
			t.Fatalf("hooks before=%d after=%d mw=%d hookTotal=%d", before, after, mw, hookTotal)
		}
	})
	t.Run("Clone_concurrent", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		base := env.b()
		base.SetSort(byMongoIDAsc()).SetLimit(100)
		var wg sync.WaitGroup
		errs := make([]error, len(qbtest.IntegrationCities))
		for i, city := range qbtest.IntegrationCities {
			wg.Go(func() {
				c := base.Clone().SetFilter(bson.D{{Key: "city", Value: city}})
				res, err := c.QueryList(ctx)
				if err != nil {
					errs[i] = err
					return
				}
				want := qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == city })
				if !slices.Equal(qbtest.DocIDs(res.Items), want) || res.Total != int64(len(want)) {
					errs[i] = fmt.Errorf("city %s want %v got %v total %d", city, want, qbtest.DocIDs(res.Items), res.Total)
				}
			})
		}
		wg.Wait()
		qbtest.AssertNoError(t, errors.Join(errs...))
	})
}

func testMongoCursorAndPage(t *testing.T, env *mongoEnv) {
	t.Run("Cursor/single_batch_by_id", func(t *testing.T) {
		t.Parallel()
		got := qbtest.CollectIntegrationCursor(t, env.b().SetCursorField("id").SetLimit(4).QueryCursor(t.Context()))
		qbtest.AssertDocIDs(t, got, qbtest.IDRange(1, 4))
	})
	t.Run("Cursor/single_batch_with_cursor_value", func(t *testing.T) {
		t.Parallel()
		got := qbtest.CollectIntegrationCursor(t, env.b().SetCursorField("id").SetCursorValue(5).SetLimit(3).QueryCursor(t.Context()))
		qbtest.AssertDocIDs(t, got, []int{6, 7, 8})
	})
	t.Run("Cursor/full_traversal_by_id", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetFilter(bson.D{{Key: "age", Value: bson.D{{Key: "$gt", Value: 20}}}})
		b.SetCursorField("id").SetLimit(4).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		qbtest.AssertDocIDs(t, got, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.Age > 20 }))
	})
	t.Run("Cursor/full_traversal_desc", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("-id").SetLimit(6).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		want := qbtest.IDRange(1, 25)
		slices.Reverse(want)
		qbtest.AssertDocIDs(t, got, want)
	})
	t.Run("Cursor/full_traversal_default_oid", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetLimit(7).SetNeedPagination(false)
		g := qbtest.DocIDs(qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context())))
		sort.Ints(g)
		if !slices.Equal(g, qbtest.IDRange(1, 25)) {
			t.Fatalf("want all 25 unique docs, got %v", g)
		}
	})
	t.Run("Cursor/early_break", func(t *testing.T) {
		t.Parallel()
		n := 0
		b := env.b()
		b.SetCursorField("id").SetLimit(5).SetNeedPagination(false)
		for _, err := range b.QueryCursor(t.Context()) {
			qbtest.AssertNoError(t, err)
			n++
			if n == 7 {
				break
			}
		}
		if n != 7 {
			t.Fatalf("n=%d", n)
		}
	})
	t.Run("Cursor/ListAPI_full_traversal", func(t *testing.T) {
		t.Parallel()
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.MongoDB).
			SetScope(builder.NewMongoScope[qbtest.IntegrationDoc](bson.D{{Key: "city", Value: "shanghai"}}, nil))
		got := qbtest.CollectIntegrationCursor(t, l.QueryCursor(t.Context(),
			builder.WithData(env.data), builder.WithCursorField("id"), builder.WithLimit(3),
			builder.WithNeedPagination(false), builder.WithNeedTotal(false)))
		qbtest.AssertDocIDs(t, got, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == "shanghai" }))
	})
	t.Run("Cursor/multi_field_compound", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("city", "id").SetLimit(5).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		want := qbtest.OrderDocIDs(env.docs, func(a, b qbtest.IntegrationDoc) bool {
			if a.City != b.City {
				return a.City < b.City
			}
			return a.ID < b.ID
		})
		qbtest.AssertDocIDs(t, got, want)
	})
	t.Run("QueryPage/same_builder_loop", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("id").SetLimit(10)
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			if cursor != nil {
				b.SetCursorValue(cursor...)
			}
			res, err := b.QueryPage(t.Context())
			if err == nil && page == 0 {
				qbtest.AssertDocTotal(t, res.Total, 25)
			}
			return res, err
		})
		qbtest.AssertDocIDs(t, all, qbtest.IDRange(1, 25))
	})
	t.Run("QueryPage/ListAPI_cross_request", func(t *testing.T) {
		t.Parallel()
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.MongoDB)
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			opts := []builder.QueryOption{builder.WithData(env.data), builder.WithCursorField("id"), builder.WithLimit(10)}
			if cursor != nil {
				opts = append(opts, builder.WithCursorValue(cursor...))
			}
			return l.QueryPage(t.Context(), opts...)
		})
		qbtest.AssertDocIDs(t, all, qbtest.IDRange(1, 25))
	})
	t.Run("QueryPage/start_as_cursor", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("id").SetStart(20).SetLimit(3)
		res, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, []int{21, 22, 23})
		if !res.HasMore {
			t.Fatal("expected HasMore")
		}
	})
	t.Run("QueryPage/exact_limit_no_false_hasMore", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetFilter(bson.D{{Key: "city", Value: "beijing"}})
		b.SetCursorField("id").SetLimit(8)
		res, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == "beijing" }))
		if res.HasMore || res.NextCursorValues != nil {
			t.Fatalf("HasMore should be false with nil cursor, got %v %v", res.HasMore, res.NextCursorValues)
		}
	})
	t.Run("QueryPage/desc_roundtrip", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("-id").SetLimit(7)
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			if cursor != nil {
				b.SetCursorValue(cursor...)
			}
			return b.QueryPage(t.Context())
		})
		want := qbtest.IDRange(1, 25)
		slices.Reverse(want)
		qbtest.AssertDocIDs(t, all, want)
	})
	t.Run("QueryPage/nonunique_as_multi_cursor_field", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("status", "id").SetLimit(6)
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			if cursor != nil {
				b.SetCursorValue(cursor...)
			}
			res, err := b.QueryPage(t.Context())
			if err == nil && res.HasMore && len(res.NextCursorValues) != 2 {
				t.Fatalf("expected 2 cursor values, got %v", res.NextCursorValues)
			}
			return res, err
		})
		qbtest.AssertDocIDs(t, all, qbtest.OrderDocIDs(env.docs, func(a, b qbtest.IntegrationDoc) bool {
			if a.Status != b.Status {
				return a.Status < b.Status
			}
			return a.ID < b.ID
		}))
	})
}

func testMongoAuxSort(t *testing.T, env *mongoEnv) {
	t.Run("AuxSort/unique_cursor_with_aux_sort_roundtrip", func(t *testing.T) {
		t.Parallel()
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			b := env.b().SetSort(bson.D{{Key: "name", Value: 1}})
			b.SetCursorField("-age").SetLimit(10)
			if cursor != nil {
				b.SetCursorValue(cursor...)
			}
			res, err := b.QueryPage(t.Context())
			if err == nil && res.HasMore && len(res.NextCursorValues) != 1 {
				t.Fatalf("expected 1 cursor value, got %v", res.NextCursorValues)
			}
			return res, err
		})
		want := qbtest.IDRange(1, 25)
		slices.Reverse(want)
		qbtest.AssertDocIDs(t, all, want)
	})
	t.Run("AuxSort/cursor_field_only_value_with_aux", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(bson.D{{Key: "age", Value: -1}})
		b.SetCursorField("id").SetCursorValue(20).SetLimit(10)
		res, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, qbtest.IDRange(21, 25))

		b2 := env.b().SetSort(bson.D{{Key: "age", Value: -1}})
		b2.SetCursorField("id").SetStart(22).SetLimit(10)
		res2, err := b2.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res2.Items, qbtest.IDRange(23, 25))
	})
	t.Run("AuxSort/multi_field_mixed_direction_resume", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(bson.D{{Key: "age", Value: 1}})
		b.SetCursorField("city", "-id").SetCursorValue("shanghai", 13).SetLimit(100)
		res, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		want := qbtest.OrderDocIDs(env.docs, func(a, b qbtest.IntegrationDoc) bool {
			if a.City != b.City {
				return a.City < b.City
			}
			return a.ID > b.ID
		})
		idx := slices.Index(want, 13)
		qbtest.AssertDocIDs(t, res.Items, want[idx+1:])
	})
	t.Run("AuxSort/QueryCursor_full_from_cursor_value", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(bson.D{{Key: "name", Value: 1}})
		b.SetCursorField("id").SetCursorValue(10).SetLimit(4).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		qbtest.AssertDocIDs(t, got, qbtest.IDRange(11, 25))
	})
}
