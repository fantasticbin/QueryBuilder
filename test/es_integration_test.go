//go:build integration

// ElasticSearch 常规查询（不含 agg）真实集成测试，需要可访问的 ES 7.x 实例
// 未设置 ES_URL 时自动跳过；已设置但连不上时失败；每次运行创建独立索引并在结束后删除
// 运行: ES_URL=http://127.0.0.1:9200 go test -tags integration -race -v -run TestESIntegration ./test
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
	"time"

	builder "github.com/fantasticbin/QueryBuilder/v2"
	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
)

const esMapping = `{
  "settings": {"number_of_shards": 2, "number_of_replicas": 0},
  "mappings": {"properties": {
    "id": {"type": "long"},
    "name": {"type": "keyword"},
    "city": {"type": "keyword"},
    "age": {"type": "integer"},
    "status": {"type": "keyword"},
    "tags": {"type": "keyword"},
    "bio": {"type": "text"},
    "email": {"type": "keyword"},
    "score": {"type": "double"},
    "created_at": {"type": "date"}
  }}
}`

type esEnv struct {
	client *elastic.Client
	url    string
	data   *core.DBProxy
	index  string
	docs   []qbtest.IntegrationDoc
}

func setupES(t *testing.T) *esEnv {
	t.Helper()
	client, url := qbtest.ConnectES(t)
	docs := qbtest.MakeIntegrationDocs()
	index := createAndSeedESIndex(t, client, docs)
	return &esEnv{
		client: client,
		url:    url,
		data:   builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(client)),
		index:  index,
		docs:   docs,
	}
}

func createAndSeedESIndex(t *testing.T, client *elastic.Client, docs []qbtest.IntegrationDoc) string {
	t.Helper()
	ctx := t.Context()
	index := qbtest.UniqueIntegrationName("qb_it")
	if _, err := client.CreateIndex(index).BodyString(esMapping).Do(ctx); err != nil {
		t.Fatalf("create index %s: %v", index, err)
	}
	qbtest.RegisterDeleteESIndexCleanup(t, client, index)

	bulk := client.Bulk().Index(index).Refresh("true")
	for _, d := range docs {
		bulk.Add(elastic.NewBulkIndexRequest().Id(fmt.Sprint(d.ID)).Doc(d))
	}
	resp, err := bulk.Do(ctx)
	if err != nil || resp.Errors {
		t.Fatalf("bulk index %s failed: %v %+v", index, err, resp)
	}
	return index
}

func (e *esEnv) b() *builder.ElasticSearchBuilder[qbtest.IntegrationDoc] {
	return builder.NewElasticSearchBuilder[qbtest.IntegrationDoc](e.data, e.index)
}

func (e *esEnv) doc(id int) qbtest.IntegrationDoc { return e.docs[id-1] }

func byIDAsc() elastic.Sorter { return elastic.NewFieldSort("id").Asc() }

func TestESIntegration(t *testing.T) {
	env := setupES(t)

	testESListAndSort(t, env)
	testESPaginationAndTotal(t, env)
	testESFieldsAndErrors(t, env)
	testESListAPIAndMiddleware(t, env)
	testESCursorAndPage(t, env)
	testESPIT(t, env)
	testESAuxSort(t, env)
}

func testESListAndSort(t *testing.T, env *esEnv) {
	listCases := []struct {
		name      string
		filter    elastic.Query
		pred      func(qbtest.IntegrationDoc) bool
		wantEmpty bool
	}{
		{"MatchAll", nil, func(qbtest.IntegrationDoc) bool { return true }, false},
		{"Term", elastic.NewTermQuery("city", "beijing"), func(d qbtest.IntegrationDoc) bool { return d.City == "beijing" }, false},
		{"Match_text", elastic.NewMatchQuery("bio", "elasticsearch"), func(d qbtest.IntegrationDoc) bool { return strings.Contains(d.Bio, "elasticsearch") }, false},
		{"Bool_nested", elastic.NewBoolQuery().
			Filter(elastic.NewBoolQuery().Should(
				elastic.NewBoolQuery().Must(elastic.NewTermQuery("status", "inactive"), elastic.NewTermQuery("tags", "vip")),
				elastic.NewRangeQuery("age").Lte(20),
			)),
			func(d qbtest.IntegrationDoc) bool {
				return (d.Status == "inactive" && slices.Contains(d.Tags, "vip")) || d.Age <= 20
			}, false},
		{"Empty_no_match", elastic.NewTermQuery("city", "nowhere"), func(qbtest.IntegrationDoc) bool { return false }, true},
	}
	for _, tc := range listCases {
		t.Run("List/"+tc.name, func(t *testing.T) {
			t.Parallel()
			b := env.b()
			if tc.filter != nil {
				b.SetFilter(tc.filter)
			}
			b.SetSort(byIDAsc()).SetLimit(100)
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
		res, err := env.b().SetSort(elastic.NewFieldSort("id").Desc()).SetLimit(5).QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, []int{25, 24, 23, 22, 21})
		qbtest.AssertDocTotal(t, res.Total, 25)
	})
	t.Run("Sort/multi_city_asc_age_desc", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetSort(elastic.NewFieldSort("city").Asc(), elastic.NewFieldSort("age").Desc()).SetLimit(100).QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		want := qbtest.OrderDocIDs(env.docs, func(a, b qbtest.IntegrationDoc) bool {
			if a.City != b.City {
				return a.City < b.City
			}
			return a.Age > b.Age
		})
		qbtest.AssertDocIDs(t, res.Items, want)
	})
	t.Run("Sort/score_relevance_match", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetFilter(elastic.NewMatchQuery("bio", "golang")).SetLimit(100).QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		got := qbtest.DocIDs(res.Items)
		sort.Ints(got)
		if want := []int{5, 10, 15, 20, 25}; !slices.Equal(got, want) {
			t.Fatalf("want %v got %v", want, got)
		}
	})
}

func testESPaginationAndTotal(t *testing.T, env *esEnv) {
	cases := []struct {
		name      string
		configure func(*builder.ElasticSearchBuilder[qbtest.IntegrationDoc])
		wantIDs   []int
		wantTotal int64
	}{
		{"Page/default_limit_10", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) { b.SetSort(byIDAsc()) }, qbtest.IDRange(1, 10), 25},
		{"Page/from10_size5", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byIDAsc()).SetStart(10).SetLimit(5)
		}, qbtest.IDRange(11, 15), 25},
		{"Page/last_partial_page", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byIDAsc()).SetStart(20).SetLimit(10)
		}, qbtest.IDRange(21, 25), 25},
		{"Page/start_beyond_total", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byIDAsc()).SetStart(100).SetLimit(10)
		}, nil, 25},
		{"Page/limit0_uses_default", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) { b.SetSort(byIDAsc()).SetLimit(0) }, qbtest.IDRange(1, 10), 25},
		{"Page/NeedPagination_false_returns_all", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byIDAsc()).SetNeedPagination(false)
		}, qbtest.IDRange(1, 25), 25},
		{"Total/NeedTotal_false", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byIDAsc()).SetLimit(5).SetNeedTotal(false)
		}, qbtest.IDRange(1, 5), 0},
		{"Total/TotalLimit_capped", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetSort(byIDAsc()).SetLimit(3).SetTotalLimit(7)
		}, qbtest.IDRange(1, 3), 7},
		{"Total/TotalLimit_above_actual", func(b *builder.ElasticSearchBuilder[qbtest.IntegrationDoc]) {
			b.SetFilter(elastic.NewTermQuery("city", "beijing")).SetSort(byIDAsc()).SetTotalLimit(1000)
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

func testESFieldsAndErrors(t *testing.T, env *esEnv) {
	t.Run("Fields/id_name_only", func(t *testing.T) {
		t.Parallel()
		res, err := env.b().SetSort(byIDAsc()).SetLimit(3).SetFields("id", "name").QueryList(t.Context())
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
		res, err := env.b().SetSort(byIDAsc()).SetLimit(1).SetFields("city", "", "city", "id").QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if got := *res.Items[0]; got.ID != 1 || got.City != env.doc(1).City || got.Name != "" {
			t.Fatalf("unexpected projection %+v", got)
		}
	})
	t.Run("Err/index_not_found", func(t *testing.T) {
		t.Parallel()
		_, err := builder.NewElasticSearchBuilder[qbtest.IntegrationDoc](env.data, env.index+"_not_exist").QueryList(t.Context())
		if err == nil || !elastic.IsNotFound(err) {
			t.Fatalf("want 404 error got %v", err)
		}
	})
	t.Run("Err/bad_query_field_type", func(t *testing.T) {
		t.Parallel()
		_, err := env.b().SetFilter(elastic.NewRangeQuery("age").Gte("not-a-number")).QueryList(t.Context())
		if err == nil {
			t.Fatal("expected ES 400 error")
		}
	})
	t.Run("Err/context_canceled", func(t *testing.T) {
		t.Parallel()
		// 使用独立 client，避免 olivere/elastic 取消请求时影响共享客户端连接状态
		client := qbtest.NewESClient(t, env.url)
		data := builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(client))
		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := builder.NewElasticSearchBuilder[qbtest.IntegrationDoc](data, env.index).QueryList(cctx)
		if !errors.Is(err, context.Canceled) && !errors.Is(err, elastic.ErrNoClient) {
			t.Fatalf("want context.Canceled (or ErrNoClient) got %v", err)
		}
	})
}

func testESListAPIAndMiddleware(t *testing.T, env *esEnv) {
	t.Run("ListAPI/Scope_and_options", func(t *testing.T) {
		t.Parallel()
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.ElasticSearch).
			SetScope(builder.NewElasticSearchScope[qbtest.IntegrationDoc](elastic.NewTermQuery("status", "active"), elastic.NewFieldSort("id").Desc()))
		res, err := l.Query(t.Context(),
			builder.WithData(env.data), builder.WithESIndex(env.index),
			builder.WithStart(2), builder.WithLimit(3), builder.WithFields("id", "status"))
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, []int{21, 19, 17})
		qbtest.AssertDocTotal(t, res.Total, 13)
		if res.Items[0].Name != "" || res.Items[0].Status != "active" {
			t.Fatalf("projection via WithFields not applied: %+v", *res.Items[0])
		}
		meta := l.GetQueryMeta()
		if meta.DataSource != builder.ElasticSearch || meta.Start != 2 || meta.Limit != 3 {
			t.Fatalf("unexpected meta %+v", meta)
		}
	})
	t.Run("Hooks_and_Middleware", func(t *testing.T) {
		t.Parallel()
		var before, after, mw int
		var hookTotal int64
		b := env.b().SetFilter(elastic.NewTermQuery("city", "shenzhen")).SetSort(byIDAsc())
		b.SetBeforeQueryHook(func(c context.Context) context.Context { before++; return c })
		b.SetAfterQueryHook(func(c context.Context, r core.Result[qbtest.IntegrationDoc], err error) {
			after++
			hookTotal = r.GetTotal()
		})
		b.Use(func(c context.Context, q builder.Querier[qbtest.IntegrationDoc], next func(context.Context) (core.Result[qbtest.IntegrationDoc], error)) (core.Result[qbtest.IntegrationDoc], error) {
			mw++
			if q.GetQueryMeta().DataSource != builder.ElasticSearch {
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
		base.SetSort(byIDAsc()).SetLimit(100)
		var wg sync.WaitGroup
		errs := make([]error, len(qbtest.IntegrationCities))
		for i, city := range qbtest.IntegrationCities {
			wg.Go(func() {
				c := base.Clone().SetFilter(elastic.NewTermQuery("city", city))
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

func testESCursorAndPage(t *testing.T, env *esEnv) {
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
	t.Run("Cursor/full_traversal_PIT_by_id", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetFilter(elastic.NewRangeQuery("age").Gt(20))
		b.SetCursorField("id").SetLimit(4).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		qbtest.AssertDocIDs(t, got, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.Age > 20 }))
	})
	t.Run("Cursor/full_traversal_PIT_desc", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("-id").SetLimit(6).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		want := qbtest.IDRange(1, 25)
		slices.Reverse(want)
		qbtest.AssertDocIDs(t, got, want)
	})
	t.Run("Cursor/full_traversal_default_shard_doc", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetLimit(7).SetNeedPagination(false)
		g := qbtest.DocIDs(qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context())))
		sort.Ints(g)
		if !slices.Equal(g, qbtest.IDRange(1, 25)) {
			t.Fatalf("want all 25 unique docs, got %v", g)
		}
	})
	t.Run("Cursor/full_traversal_non_unique_field", func(t *testing.T) {
		t.Parallel()
		b := env.b()
		b.SetCursorField("city").SetLimit(4).SetNeedPagination(false)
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
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.ElasticSearch).
			SetScope(builder.NewElasticSearchScope[qbtest.IntegrationDoc](elastic.NewTermQuery("city", "shanghai")))
		got := qbtest.CollectIntegrationCursor(t, l.QueryCursor(t.Context(),
			builder.WithData(env.data), builder.WithESIndex(env.index),
			builder.WithCursorField("id"), builder.WithLimit(3), builder.WithNeedPagination(false), builder.WithNeedTotal(false)))
		qbtest.AssertDocIDs(t, got, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == "shanghai" }))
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
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.ElasticSearch)
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			opts := []builder.QueryOption{
				builder.WithData(env.data), builder.WithESIndex(env.index),
				builder.WithCursorField("id"), builder.WithLimit(10),
			}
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
		b := env.b().SetFilter(elastic.NewTermQuery("city", "beijing"))
		b.SetCursorField("id").SetLimit(8)
		res, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.City == "beijing" }))
		if res.HasMore || res.NextCursorValues != nil {
			t.Fatalf("HasMore should be false with nil cursor, got %v %v", res.HasMore, res.NextCursorValues)
		}
	})
}

func testESPIT(t *testing.T, env *esEnv) {
	t.Run("PIT/QueryPageWithPIT_builder_loop", func(t *testing.T) {
		t.Parallel()
		var pitID string
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			b := env.b().SetFilter(elastic.NewMatchAllQuery()).SetPitKeepAlive(30 * time.Second)
			b.SetCursorField("created_at", "id").SetLimit(7)
			if pitID != "" {
				b.SetPITID(pitID).SetCursorValue(cursor...)
			}
			res, err := b.QueryPageWithPIT(t.Context())
			if err != nil {
				return nil, err
			}
			if page == 0 {
				qbtest.AssertDocTotal(t, res.Total, 25)
			}
			if !res.HasMore && res.PitID != "" {
				t.Fatalf("last page should clear PitID, got %q", res.PitID)
			}
			if res.HasMore && res.PitID == "" {
				t.Fatal("PitID empty while HasMore")
			}
			pitID = res.PitID
			return &res.CursorPageResult, nil
		})
		qbtest.AssertDocIDs(t, all, qbtest.IDRange(1, 25))
	})
	t.Run("PIT/ListAPI_desc_with_filter", func(t *testing.T) {
		t.Parallel()
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.ElasticSearch).
			SetScope(builder.NewElasticSearchScope[qbtest.IntegrationDoc](elastic.NewTermQuery("status", "active")))
		var pitID string
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			opts := []builder.QueryOption{
				builder.WithData(env.data), builder.WithESIndex(env.index),
				builder.WithCursorField("-id"), builder.WithLimit(5), builder.WithPitKeepAlive(time.Minute),
			}
			if pitID != "" {
				opts = append(opts, builder.WithPITID(pitID), builder.WithCursorValue(cursor...))
			}
			res, err := l.QueryPageWithPIT(t.Context(), opts...)
			if err != nil {
				return nil, err
			}
			pitID = res.PitID
			return &res.CursorPageResult, nil
		})
		want := qbtest.ExpectDocIDs(env.docs, func(d qbtest.IntegrationDoc) bool { return d.Status == "active" })
		slices.Reverse(want)
		qbtest.AssertDocIDs(t, all, want)
	})
	t.Run("PIT/explicit_shard_doc_cursor_field", func(t *testing.T) {
		t.Parallel()
		var pitID string
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			b := env.b()
			b.SetCursorField("id", "_shard_doc").SetLimit(7)
			if pitID != "" {
				b.SetPITID(pitID).SetCursorValue(cursor...)
			}
			res, err := b.QueryPageWithPIT(t.Context())
			if err != nil {
				return nil, err
			}
			if res.HasMore && len(res.NextCursorValues) != 2 {
				t.Fatalf("expected 2 cursor values, got %v", res.NextCursorValues)
			}
			pitID = res.PitID
			return &res.CursorPageResult, nil
		})
		qbtest.AssertDocIDs(t, all, qbtest.IDRange(1, 25))
	})
	t.Run("PIT/snapshot_isolation", func(t *testing.T) {
		t.Parallel()
		// 使用独立临时索引验证写入隔离，完全避免污染共享只读索引并支持并发执行
		ctx := t.Context()
		isoIndex := createAndSeedESIndex(t, env.client, env.docs)
		newIsoB := func() *builder.ElasticSearchBuilder[qbtest.IntegrationDoc] {
			return builder.NewElasticSearchBuilder[qbtest.IntegrationDoc](env.data, isoIndex)
		}

		b := newIsoB().SetPitKeepAlive(time.Minute)
		b.SetCursorField("id").SetLimit(10)
		p1, err := b.QueryPageWithPIT(ctx)
		qbtest.AssertNoError(t, err)

		pit := p1.PitID
		defer func() {
			if pit != "" {
				closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = env.client.ClosePointInTime(pit).Do(closeCtx)
			}
		}()

		extra := qbtest.IntegrationDoc{ID: 999, Name: "user999", City: "beijing", CreatedAt: "2027-01-01T00:00:00Z"}
		if _, err := env.client.Index().Index(isoIndex).Id("999").BodyJson(extra).Refresh("true").Do(ctx); err != nil {
			t.Fatal(err)
		}

		all := slices.Clone(p1.Items)
		cur := p1.NextCursorValues
		for range 10 {
			if pit == "" {
				break
			}
			b2 := newIsoB()
			b2.SetCursorField("id").SetLimit(10)
			b2.SetPITID(pit).SetCursorValue(cur...)
			p, err := b2.QueryPageWithPIT(ctx)
			qbtest.AssertNoError(t, err)
			all = append(all, p.Items...)
			pit, cur = p.PitID, p.NextCursorValues
		}
		if pit != "" {
			t.Fatalf("expected PIT pagination to finish within 10 pages, remaining pit=%q", pit)
		}
		qbtest.AssertDocIDs(t, all, qbtest.IDRange(1, 25))
	})
}

func testESAuxSort(t *testing.T, env *esEnv) {
	t.Run("AuxSort/QueryPage_roundtrip_nonunique_cursor", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(elastic.NewFieldSort("id").Asc())
		b.SetCursorField("status").SetLimit(6)
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			if cursor != nil {
				b.SetCursorValue(cursor...)
			}
			res, err := b.QueryPage(t.Context())
			if err == nil && res.HasMore && len(res.NextCursorValues) != 2 {
				t.Fatalf("expected cursor+aux values, got %v", res.NextCursorValues)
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
	t.Run("AuxSort/QueryPageWithPIT_ListAPI_roundtrip", func(t *testing.T) {
		t.Parallel()
		l := builder.NewList[qbtest.IntegrationDoc]().SetDataSource(builder.ElasticSearch).
			SetScope(builder.NewElasticSearchScope[qbtest.IntegrationDoc](nil, elastic.NewFieldSort("id").Desc()))
		var pitID string
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			opts := []builder.QueryOption{
				builder.WithData(env.data), builder.WithESIndex(env.index),
				builder.WithCursorField("city"), builder.WithLimit(4),
			}
			if pitID != "" {
				opts = append(opts, builder.WithPITID(pitID), builder.WithCursorValue(cursor...))
			}
			res, err := l.QueryPageWithPIT(t.Context(), opts...)
			if err != nil {
				return nil, err
			}
			pitID = res.PitID
			return &res.CursorPageResult, nil
		})
		qbtest.AssertDocIDs(t, all, qbtest.OrderDocIDs(env.docs, func(a, b qbtest.IntegrationDoc) bool {
			if a.City != b.City {
				return a.City < b.City
			}
			return a.ID > b.ID
		}))
	})
	t.Run("AuxSort/QueryPage_cross_request_new_builder", func(t *testing.T) {
		t.Parallel()
		all := qbtest.DrainIntegrationPages(t, 10, func(page int, cursor []any) (*core.CursorPageResult[qbtest.IntegrationDoc], error) {
			b := env.b().SetSort(elastic.NewFieldSort("name").Asc())
			b.SetCursorField("-age").SetLimit(10)
			if cursor != nil {
				b.SetCursorValue(cursor...)
			}
			return b.QueryPage(t.Context())
		})
		want := qbtest.IDRange(1, 25)
		slices.Reverse(want)
		qbtest.AssertDocIDs(t, all, want)
	})
	t.Run("AuxSort/cursor_field_only_value_uses_filter", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(elastic.NewFieldSort("age").Desc())
		b.SetCursorField("id").SetCursorValue(20).SetLimit(10)
		res, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res.Items, qbtest.IDRange(21, 25))

		b2 := env.b().SetSort(elastic.NewFieldSort("age").Desc())
		b2.SetCursorField("id").SetStart(22).SetLimit(10)
		res2, err := b2.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertDocIDs(t, res2.Items, qbtest.IDRange(23, 25))
	})
	t.Run("AuxSort/cursor_field_only_multi_field_mixed_direction", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(elastic.NewFieldSort("age").Asc())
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
	t.Run("AuxSort/QueryCursor_full_traversal_from_cursor_value", func(t *testing.T) {
		t.Parallel()
		b := env.b().SetSort(elastic.NewFieldSort("name").Asc())
		b.SetCursorField("id").SetCursorValue(10).SetLimit(4).SetNeedPagination(false)
		got := qbtest.CollectIntegrationCursor(t, b.QueryCursor(t.Context()))
		qbtest.AssertDocIDs(t, got, qbtest.IDRange(11, 25))
	})
}
