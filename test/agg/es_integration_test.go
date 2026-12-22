//go:build integration

// Elasticsearch 聚合集成测试（含通用套件 + ES 后端特有能力）。
// 运行: ES_URL=http://127.0.0.1:9200 go test -tags integration -race -v ./test/agg -run TestESAggIntegration
package agg_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/agg"
	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	aggtest "github.com/fantasticbin/QueryBuilder/v2/test/agg"
	"github.com/olivere/elastic/v7"
)

type esRegionRow struct {
	Region        string   `json:"region"`
	Total         int64    `json:"total"`
	AmountSum     *float64 `json:"amount_sum"`
	Buyers        int64    `json:"buyers"`
	UniqueAmount  *float64 `json:"unique_amount"`
	PaidBuyers    int64    `json:"paid_buyers"`
	UniquePaidAmt *float64 `json:"unique_paid_amount"`
}

type esScalarRow struct {
	Total     int64    `json:"total"`
	Buyers    int64    `json:"buyers"`
	UniqueAmt *float64 `json:"unique_amount"`
	DateMin   *float64 `json:"date_min"`
	DateMax   *float64 `json:"date_max"`
}

type esDayRow struct {
	Day   string   `json:"day"`
	Total int64    `json:"total"`
	Sum   *float64 `json:"amount_sum"`
}

type esAggEnv struct {
	client *elastic.Client
	data   *core.DBProxy
	index  string
	docs   []aggtest.AggDoc
}

func setupESAgg(t *testing.T) *esAggEnv {
	t.Helper()
	client, _ := qbtest.ConnectES(t)
	ctx := t.Context()
	index := qbtest.UniqueIntegrationName("qb-agg")
	mapping := `{
  "settings": {"number_of_shards": 2, "number_of_replicas": 0},
  "mappings": {"properties": {
    "id": {"type": "integer"},
    "region": {"type": "keyword"},
    "channel": {"type": "keyword"},
    "status": {"type": "keyword"},
    "customer_id": {"type": "keyword"},
    "amount": {"type": "double"},
    "quantity": {"type": "integer"},
    "created_at": {"type": "date"},
    "bio": {"type": "text"},
    "sku": {"type": "keyword"}
  }}
}`
	_, err := client.CreateIndex(index).BodyString(mapping).Do(ctx)
	qbtest.AssertNoError(t, err)
	qbtest.RegisterDeleteESIndexCleanup(t, client, index)

	docs := aggtest.MakeAggDocs()
	bulk := client.Bulk().Index(index)
	for _, d := range docs {
		bulk = bulk.Add(elastic.NewBulkIndexRequest().Id(fmt.Sprintf("%d", d.ID)).Doc(d))
	}
	resp, err := bulk.Refresh("true").Do(ctx)
	qbtest.AssertNoError(t, err)
	if resp.Errors {
		t.Fatalf("bulk index errors: %+v", resp.Items)
	}
	return &esAggEnv{
		client: client,
		data:   core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(client)),
		index:  index,
		docs:   docs,
	}
}

func TestESAggIntegration(t *testing.T) {
	env := setupESAgg(t)
	byRegion := aggtest.GroupDocs(env.docs, "region")

	t.Run("Generic", func(t *testing.T) {
		aggtest.RunGenericSuite(t, aggtest.SuiteConfig{
			Docs: env.docs,
			NewRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewElasticSearchBuilder[aggtest.GenericRow](env.data, env.index)
			},
			NewNoMatchRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewElasticSearchBuilder[aggtest.GenericRow](env.data, env.index).
					SetFilter(elastic.NewTermQuery("status", "nope"))
			},
			NewAllNullRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewElasticSearchBuilder[aggtest.GenericRow](env.data, env.index).
					SetFilter(elastic.NewTermsQuery("id", 9, 18, 27, 36))
			},
			NewScalarBuilder: func() agg.Builder[aggtest.GenericScalar] {
				return agg.NewElasticSearchBuilder[aggtest.GenericScalar](env.data, env.index)
			},
			NewNoMatchScalar: func() agg.Builder[aggtest.GenericScalar] {
				return agg.NewElasticSearchBuilder[aggtest.GenericScalar](env.data, env.index).
					SetFilter(elastic.NewTermQuery("status", "nope"))
			},
			NewMapBuilder: func() agg.Builder[map[string]any] {
				return agg.NewElasticSearchBuilder[map[string]any](env.data, env.index)
			},
			NewIntRowBuilder: func() agg.Builder[aggtest.IntDecodeRow] {
				return agg.NewElasticSearchBuilder[aggtest.IntDecodeRow](env.data, env.index)
			},
			CloneRowBuilder: func(b agg.Builder[aggtest.GenericRow]) agg.Builder[aggtest.GenericRow] {
				return b.(*agg.ElasticSearchBuilder[aggtest.GenericRow]).Clone()
			},
			GtDateValue:          "2026-01-05T12:00:00Z",
			NoMatchScalarSumZero: true,
			AllNullGroupSumZero:  true,
			CheckMapRow: func(t *testing.T, rows []*map[string]any, _ []aggtest.AggDoc) {
				t.Helper()
				if _, ok := (*rows[0])["total"].(float64); !ok {
					t.Fatalf("expected float64 JSON number in map row, got %T", (*rows[0])["total"])
				}
			},
		})
	})

	t.Run("ESSpecific/CountDistinct_cardinality_and_scalar_date_bounds", func(t *testing.T) {
		t.Parallel()
		b := agg.NewElasticSearchBuilder[esScalarRow](env.data, env.index)
		b.Count("total").CountDistinct("customer_id", "buyers").
			Min("created_at", "date_min").Max("created_at", "date_max")
		res, err := b.Query(t.Context())
		qbtest.AssertNoError(t, err)
		want := int64(aggtest.UniqueCustomers(env.docs))
		if aggtest.Abs64(res.Rows[0].Buyers-want) > 1 {
			t.Fatalf("cardinality buyers=%d exact=%d (tolerance ±1)", res.Rows[0].Buyers, want)
		}
		base := aggtest.SeedBaseTime()
		aggtest.PtrAlmostEqual(t, res.Rows[0].DateMin, float64(base.UnixMilli()), 0, "date_min")
		aggtest.PtrAlmostEqual(t, res.Rows[0].DateMax, float64(base.AddDate(0, 0, 9).UnixMilli()), 0, "date_max")
	})

	t.Run("ESSpecific/DistinctIf_under_group", func(t *testing.T) {
		t.Parallel()
		b := agg.NewElasticSearchBuilder[esRegionRow](env.data, env.index)
		b.GroupBy("region", "region").Count("total").
			CountDistinctIf("customer_id", "paid_buyers", "status = ?", "paid").
			SumDistinctIf("amount", "unique_paid_amount", "status = ?", "paid").
			SetLimit(20).SetNeedTotal(false)
		res, err := b.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 3 {
			t.Fatalf("expected 3 region rows, got %d", len(res.Rows))
		}
		for _, row := range res.Rows {
			paid := aggtest.FilterDocs(byRegion[row.Region], func(d aggtest.AggDoc) bool { return d.Status == "paid" })
			if aggtest.Abs64(row.PaidBuyers-int64(aggtest.UniqueCustomers(paid))) > 1 {
				t.Fatalf("%s paid_buyers=%d want≈%d", row.Region, row.PaidBuyers, aggtest.UniqueCustomers(paid))
			}
			aggtest.PtrAlmostEqual(t, row.UniquePaidAmt, aggtest.UniqueAmounts(paid), 1e-6, row.Region+".unique_paid")
		}
	})

	t.Run("ESSpecific/SumDistinct_dedupe_semantics", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		longIdx := qbtest.UniqueIntegrationName("qb-agg-sd-long")
		dblIdx := qbtest.UniqueIntegrationName("qb-agg-sd-double")
		for idx, typ := range map[string]string{longIdx: "long", dblIdx: "double"} {
			body := `{"settings":{"number_of_shards":2,"number_of_replicas":0},"mappings":{"properties":{"g":{"type":"keyword"},"v":{"type":"` + typ + `"},"tag":{"type":"keyword"}}}}`
			_, err := env.client.CreateIndex(idx).BodyString(body).Do(ctx)
			qbtest.AssertNoError(t, err)
			qbtest.RegisterDeleteESIndexCleanup(t, env.client, idx)
		}
		type vdoc struct {
			idx, g, tag string
			v           any
		}
		docs := []vdoc{
			{longIdx, "a", "x", 1}, {longIdx, "a", "y", 1}, {longIdx, "a", "x", -5}, {longIdx, "a", "x", nil},
			{longIdx, "b", "x", 7}, {longIdx, "b", "x", 1000000000000}, {longIdx, "b", "y", 1000000000000},
			{dblIdx, "a", "x", 1.0}, {dblIdx, "a", "y", 2.5}, {dblIdx, "a", "y", -5.0}, {dblIdx, "a", "x", 2.5},
			{dblIdx, "b", "y", 7.0}, {dblIdx, "b", "y", nil}, {dblIdx, "c", "x", nil},
		}
		bulk := env.client.Bulk()
		for i, d := range docs {
			src := map[string]any{"g": d.g, "tag": d.tag}
			if d.v != nil {
				src["v"] = d.v
			}
			bulk = bulk.Add(elastic.NewBulkIndexRequest().Index(d.idx).Id(fmt.Sprint(i)).Routing(fmt.Sprint(i)).Doc(src))
		}
		resp, err := bulk.Refresh("true").Do(ctx)
		qbtest.AssertNoError(t, err)
		if resp.Errors {
			t.Fatalf("bulk errors: %+v", resp.Items)
		}

		both := longIdx + "," + dblIdx
		want := func(pred func(vdoc) bool) float64 {
			seen := map[float64]bool{}
			var s float64
			for _, d := range docs {
				if d.v == nil || !pred(d) {
					continue
				}
				var f float64
				switch x := d.v.(type) {
				case int:
					f = float64(x)
				case float64:
					f = x
				}
				if !seen[f] {
					seen[f] = true
					s += f
				}
			}
			return s
		}

		type row struct {
			G string   `json:"g"`
			U *float64 `json:"u"`
			X *float64 `json:"ux"`
		}
		res, err := agg.NewElasticSearchBuilder[row](env.data, both).
			SumDistinct("v", "u").SumDistinctIf("v", "ux", "tag = ?", "x").Query(ctx)
		qbtest.AssertNoError(t, err)
		aggtest.PtrAlmostEqual(t, res.Rows[0].U, want(func(vdoc) bool { return true }), 1e-6, "scalar.u")
		aggtest.PtrAlmostEqual(t, res.Rows[0].X, want(func(d vdoc) bool { return d.tag == "x" }), 1e-6, "scalar.ux")

		gres, err := agg.NewElasticSearchBuilder[row](env.data, both).
			GroupBy("g", "g").SumDistinct("v", "u").SumDistinctIf("v", "ux", "tag = ?", "x").
			SetLimit(10).SetNeedTotal(false).Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(gres.Rows) != 3 {
			t.Fatalf("expected 3 groups, got %d", len(gres.Rows))
		}
		for _, r := range gres.Rows {
			g := r.G
			aggtest.PtrAlmostEqual(t, r.U, want(func(d vdoc) bool { return d.g == g }), 1e-6, g+".u")
			aggtest.PtrAlmostEqual(t, r.X, want(func(d vdoc) bool { return d.g == g && d.tag == "x" }), 1e-6, g+".ux")
		}

		eres, err := agg.NewElasticSearchBuilder[row](env.data, longIdx).
			SetFilter(elastic.NewTermQuery("g", "none")).SumDistinct("v", "u").Query(ctx)
		qbtest.AssertNoError(t, err)
		aggtest.PtrAlmostEqual(t, eres.Rows[0].U, 0, 0, "empty.u")
	})

	t.Run("ESSpecific/GroupByDate_UTC_and_cross_day_timezone", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		// 1) UTC day buckets
		res, err := agg.NewElasticSearchBuilder[esDayRow](env.data, env.index).
			GroupByDate("created_at", "day", agg.TimeIntervalDay).
			Count("total").Sum("amount", "amount_sum").SetLimit(100).SetNeedTotal(true).Query(ctx)
		qbtest.AssertNoError(t, err)

		wantUTC := map[string][]aggtest.AggDoc{}
		for _, d := range env.docs {
			ts, err := time.Parse(time.RFC3339, d.CreatedAt)
			qbtest.AssertNoError(t, err)
			k := ts.UTC().Format("2006-01-02")
			wantUTC[k] = append(wantUTC[k], d)
		}
		if int(res.Total) != len(wantUTC) || len(res.Rows) != len(wantUTC) {
			t.Fatalf("UTC day buckets=%d total=%d want=%d", len(res.Rows), res.Total, len(wantUTC))
		}
		for _, r := range res.Rows {
			parsed, err := time.Parse(time.RFC3339Nano, r.Day)
			qbtest.AssertNoError(t, err)
			docs := wantUTC[parsed.UTC().Format("2006-01-02")]
			if r.Total != int64(len(docs)) {
				t.Fatalf("UTC day %s total=%d want=%d", r.Day, r.Total, len(docs))
			}
			aggtest.PtrAlmostEqual(t, r.Sum, aggtest.SumFloat64(aggtest.Amounts(docs)), 1e-6, r.Day)
		}

		// 2) Pacific/Kiritimati (UTC+14)：使 12:00Z 跨日到次日 02:00，逐桶精确比对桶键与计数
		loc, err := time.LoadLocation("Pacific/Kiritimati")
		qbtest.AssertNoError(t, err)
		tzRes, err := agg.NewElasticSearchBuilder[esDayRow](env.data, env.index).
			GroupByDateWithTimeZone("created_at", "day", agg.TimeIntervalDay, "Pacific/Kiritimati").
			Count("total").SetLimit(100).SetNeedTotal(true).Query(ctx)
		qbtest.AssertNoError(t, err)

		wantTZ := map[string]int64{}
		for _, d := range env.docs {
			ts, err := time.Parse(time.RFC3339, d.CreatedAt)
			qbtest.AssertNoError(t, err)
			wantTZ[ts.In(loc).Format("2006-01-02")]++
		}
		if len(tzRes.Rows) != len(wantTZ) || tzRes.Total != int64(len(wantTZ)) {
			t.Fatalf("tz buckets=%d total=%d want=%d", len(tzRes.Rows), tzRes.Total, len(wantTZ))
		}
		for _, r := range tzRes.Rows {
			parsed, err := time.Parse(time.RFC3339Nano, r.Day)
			qbtest.AssertNoError(t, err)
			dayKey := parsed.In(loc).Format("2006-01-02")
			if r.Total != wantTZ[dayKey] {
				t.Fatalf("tz bucket %s (key=%s) total=%d want=%d", r.Day, dayKey, r.Total, wantTZ[dayKey])
			}
		}
	})

	t.Run("ESSpecific/Having_bucket_selector_and_TotalLimit", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		var sums []float64
		for _, docs := range byRegion {
			sums = append(sums, aggtest.SumFloat64(aggtest.Amounts(docs)))
		}
		sort.Float64s(sums)
		threshold := sums[len(sums)-1]

		res, err := agg.NewElasticSearchBuilder[esRegionRow](env.data, env.index).
			GroupBy("region", "region").Count("total").Sum("amount", "amount_sum").
			Having("amount_sum >= ?", threshold).OrderByDesc("amount_sum").
			SetLimit(10).SetNeedTotal(true).Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 1 || res.Total != 1 || *res.Rows[0].AmountSum+1e-6 < threshold {
			t.Fatalf("unexpected having result: %+v total=%d", res.Rows, res.Total)
		}

		// TotalLimit=2 截断 6 个 SKU 的总数统计，同时页数据仍按 Limit 返回
		type skuRow struct {
			SKU   string `json:"sku"`
			Total int64  `json:"total"`
		}
		skuRes, err := agg.NewElasticSearchBuilder[skuRow](env.data, env.index).
			GroupBy("sku", "sku").Count("total").SetNeedTotal(true).SetTotalLimit(2).SetLimit(10).Query(ctx)
		qbtest.AssertNoError(t, err)
		if skuRes.Total != 2 || len(skuRes.Rows) != 6 {
			t.Fatalf("TotalLimit=2 got total=%d rows=%d, want 2/6", skuRes.Total, len(skuRes.Rows))
		}
	})

	t.Run("ESSpecific/SetFilter_and_Clone_filter_race", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		wantAll := map[string]int64{}
		wantPaid := map[string]int64{}
		for r, docs := range byRegion {
			wantAll[r] = int64(len(docs))
			wantPaid[r] = int64(len(aggtest.FilterDocs(docs, func(d aggtest.AggDoc) bool { return d.Status == "paid" })))
		}

		base := agg.NewElasticSearchBuilder[esRegionRow](env.data, env.index)
		base.GroupBy("region", "region").Count("total").Sum("amount", "amount_sum").SetLimit(10)

		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := range 8 {
			wg.Go(func() {
				c := base.Clone()
				want := wantAll
				if i%2 == 0 {
					c.SetFilter(elastic.NewTermQuery("status", "paid"))
					want = wantPaid
				}
				res, err := c.Query(ctx)
				if err != nil {
					errCh <- err
					return
				}
				if len(res.Rows) != len(want) {
					errCh <- fmt.Errorf("clone %d rows=%d want=%d", i, len(res.Rows), len(want))
					return
				}
				for _, row := range res.Rows {
					if row.Total != want[row.Region] {
						errCh <- fmt.Errorf("clone %d region=%s total=%d want=%d (filter cross-talk!)", i, row.Region, row.Total, want[row.Region])
						return
					}
				}
			})
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})

	t.Run("ESSpecific/Decode_and_runtime_errors", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		type badRow struct {
			Total string `json:"total"`
		}
		_, err := agg.NewElasticSearchBuilder[badRow](env.data, env.index).Count("total").Query(ctx)
		if err == nil || !strings.Contains(err.Error(), "decoding elasticsearch aggregate row") {
			t.Fatalf("want decode error, got %v", err)
		}

		type intAvgRow struct {
			A int `json:"a"`
		}
		if _, err := agg.NewElasticSearchBuilder[intAvgRow](env.data, env.index).Avg("quantity", "a").Query(ctx); err == nil {
			t.Fatal("expected unmarshal error for float avg into int")
		}

		// composite terms on analyzed text -> ES 400 / fielddata
		if _, err := agg.NewElasticSearchBuilder[esRegionRow](env.data, env.index).
			GroupBy("bio", "region").Count("total").SetLimit(10).Query(ctx); err == nil {
			t.Fatal("expected ES error for terms aggregation on analyzed text field")
		}

		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := agg.NewElasticSearchBuilder[esRegionRow](env.data, env.index).
			GroupBy("region", "region").Count("total").Query(cctx); err == nil {
			t.Fatal("expected error for canceled context")
		}
	})
}
