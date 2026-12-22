//go:build integration

// MongoDB 聚合集成测试（含通用套件 + MongoDB 后端特有能力）。
// 运行: MONGO_URI=mongodb://127.0.0.1:27017 go test -tags integration -race -v ./test/agg -run TestMongoAggIntegration
package agg_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/agg"
	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	aggtest "github.com/fantasticbin/QueryBuilder/v2/test/agg"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type mongoRegionRow struct {
	Region     string   `bson:"region"`
	Total      int64    `bson:"total"`
	Buyers     int64    `bson:"buyers"`
	UniqueAmt  *float64 `bson:"unique_amount"`
	PaidSum    *float64 `bson:"paid_sum"`
	PaidBuyers int64    `bson:"paid_buyers"`
	UniquePaid *float64 `bson:"unique_paid_amount"`
}

type mongoDayRow struct {
	Day   time.Time `bson:"day"`
	Total int64     `bson:"total"`
	Sum   *float64  `bson:"amount_sum"`
}

type mongoAggEnv struct {
	db   *mongo.Database
	coll *mongo.Collection
	data *core.DBProxy
	docs []aggtest.AggDoc
}

func setupMongoAgg(t *testing.T) *mongoAggEnv {
	t.Helper()
	_, db, _ := qbtest.ConnectMongoDatabase(t, "qb_agg")
	coll := db.Collection(qbtest.UniqueIntegrationName("orders"))

	docs := aggtest.MakeAggDocs()
	payload := make([]any, 0, len(docs))
	for _, d := range docs {
		created, err := time.Parse(time.RFC3339, d.CreatedAt)
		qbtest.AssertNoError(t, err)
		m := bson.D{{Key: "id", Value: d.ID}}
		if d.Region != nil {
			m = append(m, bson.E{Key: "region", Value: *d.Region})
		}
		m = append(m,
			bson.E{Key: "channel", Value: d.Channel},
			bson.E{Key: "status", Value: d.Status},
			bson.E{Key: "customer_id", Value: d.CustomerID},
		)
		if d.Amount != nil {
			m = append(m, bson.E{Key: "amount", Value: *d.Amount})
		}
		m = append(m,
			bson.E{Key: "quantity", Value: d.Quantity},
			bson.E{Key: "created_at", Value: created},
			bson.E{Key: "bio", Value: d.Bio},
			bson.E{Key: "sku", Value: d.SKU},
		)
		payload = append(payload, m)
	}
	_, err := coll.InsertMany(t.Context(), payload)
	qbtest.AssertNoError(t, err)

	return &mongoAggEnv{
		db:   db,
		coll: coll,
		data: core.NewDBProxyWithAdapters(core.NewMongoAdapter(coll)),
		docs: docs,
	}
}

func TestMongoAggIntegration(t *testing.T) {
	env := setupMongoAgg(t)
	byRegion := aggtest.GroupDocs(env.docs, "region")

	t.Run("Generic", func(t *testing.T) {
		aggtest.RunGenericSuite(t, aggtest.SuiteConfig{
			Docs: env.docs,
			NewRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewMongoBuilder[aggtest.GenericRow](env.data)
			},
			NewNoMatchRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewMongoBuilder[aggtest.GenericRow](env.data).
					SetFilter(bson.D{{Key: "status", Value: "nope"}})
			},
			NewAllNullRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewMongoBuilder[aggtest.GenericRow](env.data).
					SetFilter(bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: bson.A{9, 18, 27, 36}}}}})
			},
			NewScalarBuilder: func() agg.Builder[aggtest.GenericScalar] {
				return agg.NewMongoBuilder[aggtest.GenericScalar](env.data)
			},
			NewNoMatchScalar: func() agg.Builder[aggtest.GenericScalar] {
				return agg.NewMongoBuilder[aggtest.GenericScalar](env.data).
					SetFilter(bson.D{{Key: "status", Value: "nope"}})
			},
			NewMapBuilder: func() agg.Builder[map[string]any] {
				return agg.NewMongoBuilder[map[string]any](env.data)
			},
			NewIntRowBuilder: func() agg.Builder[aggtest.IntDecodeRow] {
				return agg.NewMongoBuilder[aggtest.IntDecodeRow](env.data)
			},
			CloneRowBuilder: func(b agg.Builder[aggtest.GenericRow]) agg.Builder[aggtest.GenericRow] {
				return b.(*agg.MongoBuilder[aggtest.GenericRow]).Clone()
			},
			GtDateValue:         time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC),
			AllNullGroupSumZero: true,
			CheckMapRow: func(t *testing.T, rows []*map[string]any, _ []aggtest.AggDoc) {
				t.Helper()
				row := *rows[0]
				if _, ok := row["total"].(int32); !ok {
					t.Fatalf("expected int32 total in map row, got %T", row["total"])
				}
				if _, ok := row["day"].(bson.DateTime); !ok {
					t.Fatalf("expected bson.DateTime in map row, got %T", row["day"])
				}
			},
		})
	})

	t.Run("MongoSpecific/TotalLimit_live", func(t *testing.T) {
		t.Parallel()
		res, err := agg.NewMongoBuilder[mongoRegionRow](env.data).
			GroupBy("customer_id", "region").Count("total").SetTotalLimit(3).SetLimit(2).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 2 || res.Total != 3 {
			t.Fatalf("TotalLimit=3 on 8 customers got rows=%d total=%d", len(res.Rows), res.Total)
		}
	})

	t.Run("MongoSpecific/SetFilter_bson_and_isolation", func(t *testing.T) {
		t.Parallel()
		filter := bson.D{{Key: "channel", Value: bson.D{{Key: "$in", Value: bson.A{"app"}}}}}
		b := agg.NewMongoBuilder[mongoRegionRow](env.data).SetFilter(filter)
		filter[0].Value.(bson.D)[0].Value.(bson.A)[0] = "web" // 事后修改调用方切片不得影响构建器
		b.GroupBy("region", "region").Count("total").SumIf("amount", "paid_sum", "status = ?", "paid")

		res, err := b.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 3 || res.Total != 3 {
			t.Fatalf("rows=%d total=%d", len(res.Rows), res.Total)
		}
		for _, r := range res.Rows {
			app := aggtest.FilterDocs(byRegion[r.Region], func(d aggtest.AggDoc) bool { return d.Channel == "app" })
			e := aggtest.ComputeAgg(app)
			if r.Total != e.Total {
				t.Fatalf("%s total=%d want=%d", r.Region, r.Total, e.Total)
			}
			aggtest.PtrAlmostEqual(t, r.PaidSum, e.PaidSum, 1e-9, r.Region+".paid_sum")
		}
	})

	t.Run("MongoSpecific/Distinct_addToSet_exact_and_scalar_dates", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		res, err := agg.NewMongoBuilder[mongoRegionRow](env.data).
			GroupBy("region", "region").Count("total").
			CountDistinct("customer_id", "buyers").SumDistinct("amount", "unique_amount").
			CountDistinctIf("customer_id", "paid_buyers", "status = ?", "paid").
			SumDistinctIf("amount", "unique_paid_amount", "status = ?", "paid").Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 3 {
			t.Fatalf("rows=%d", len(res.Rows))
		}
		for _, r := range res.Rows {
			docs := byRegion[r.Region]
			paid := aggtest.FilterDocs(docs, func(d aggtest.AggDoc) bool { return d.Status == "paid" })
			if r.Buyers != int64(aggtest.UniqueCustomers(docs)) || r.PaidBuyers != int64(aggtest.UniqueCustomers(paid)) {
				t.Fatalf("%s buyers=%d/%d paid=%d/%d", r.Region, r.Buyers, aggtest.UniqueCustomers(docs), r.PaidBuyers, aggtest.UniqueCustomers(paid))
			}
			aggtest.PtrAlmostEqual(t, r.UniqueAmt, aggtest.UniqueAmounts(docs), 1e-9, r.Region+".unique")
			aggtest.PtrAlmostEqual(t, r.UniquePaid, aggtest.UniqueAmounts(paid), 1e-9, r.Region+".unique_paid")
		}

		type sc struct {
			Buyers int64      `bson:"buyers"`
			U      *float64   `bson:"unique_amount"`
			DMin   *time.Time `bson:"date_min"`
			DMax   *time.Time `bson:"date_max"`
		}
		sres, err := agg.NewMongoBuilder[sc](env.data).
			CountDistinct("customer_id", "buyers").SumDistinct("amount", "unique_amount").
			Min("created_at", "date_min").Max("created_at", "date_max").Query(ctx)
		qbtest.AssertNoError(t, err)
		if sres.Rows[0].Buyers != int64(aggtest.UniqueCustomers(env.docs)) {
			t.Fatalf("scalar buyers=%d", sres.Rows[0].Buyers)
		}
		aggtest.PtrAlmostEqual(t, sres.Rows[0].U, aggtest.UniqueAmounts(env.docs), 1e-9, "scalar unique amount")
		base := aggtest.SeedBaseTime()
		if sres.Rows[0].DMin == nil || !sres.Rows[0].DMin.Equal(base) || sres.Rows[0].DMax == nil || !sres.Rows[0].DMax.Equal(base.AddDate(0, 0, 9)) {
			t.Fatalf("scalar date bounds = %v / %v", sres.Rows[0].DMin, sres.Rows[0].DMax)
		}
	})

	t.Run("MongoSpecific/GroupByDate_intervals_and_timezones", func(t *testing.T) {
		t.Parallel()
		dateCases := []struct {
			iv  agg.TimeInterval
			tz  string
			cut func(time.Time) time.Time
		}{
			{agg.TimeIntervalDay, "", func(x time.Time) time.Time { return time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, x.Location()) }},
			{agg.TimeIntervalDay, "Pacific/Kiritimati", func(x time.Time) time.Time { return time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, x.Location()) }},
			{agg.TimeIntervalDay, "America/Los_Angeles", func(x time.Time) time.Time { return time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, x.Location()) }},
			// 修复原 Truncate(time.Hour).Add(-30m) 算法 Bug：直接按本地时区归零分秒
			{agg.TimeIntervalHour, "Asia/Kolkata", func(x time.Time) time.Time {
				return time.Date(x.Year(), x.Month(), x.Day(), x.Hour(), 0, 0, 0, x.Location())
			}},
			{agg.TimeIntervalWeek, "Asia/Shanghai", func(x time.Time) time.Time {
				d := time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, x.Location())
				return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
			}},
			{agg.TimeIntervalMonth, "", func(x time.Time) time.Time { return time.Date(x.Year(), x.Month(), 1, 0, 0, 0, 0, x.Location()) }},
			{agg.TimeIntervalQuarter, "", func(x time.Time) time.Time {
				return time.Date(x.Year(), ((x.Month()-1)/3)*3+1, 1, 0, 0, 0, 0, x.Location())
			}},
			{agg.TimeIntervalYear, "Asia/Tokyo", func(x time.Time) time.Time { return time.Date(x.Year(), 1, 1, 0, 0, 0, 0, x.Location()) }},
		}

		for _, dc := range dateCases {
			t.Run(string(dc.iv)+"_"+strings.ReplaceAll(dc.tz, "/", "_"), func(t *testing.T) {
				t.Parallel()
				loc := time.UTC
				b := agg.NewMongoBuilder[mongoDayRow](env.data)
				if dc.tz != "" {
					var err error
					loc, err = time.LoadLocation(dc.tz)
					qbtest.AssertNoError(t, err)
					b.GroupByDateWithTimeZone("created_at", "day", dc.iv, dc.tz)
				} else {
					b.GroupByDate("created_at", "day", dc.iv)
				}
				res, err := b.Count("total").Sum("amount", "amount_sum").SetLimit(100).Query(t.Context())
				qbtest.AssertNoError(t, err)

				type ex struct {
					n int64
					s float64
				}
				want := map[int64]*ex{}
				for _, d := range env.docs {
					ts, err := time.Parse(time.RFC3339, d.CreatedAt)
					qbtest.AssertNoError(t, err)
					k := dc.cut(ts.In(loc)).UTC().UnixMilli()
					if want[k] == nil {
						want[k] = &ex{}
					}
					want[k].n++
					if d.Amount != nil {
						want[k].s += *d.Amount
					}
				}
				if len(res.Rows) != len(want) || res.Total != int64(len(want)) {
					t.Fatalf("buckets=%d total=%d want=%d", len(res.Rows), res.Total, len(want))
				}
				for i, r := range res.Rows {
					w := want[r.Day.UTC().UnixMilli()]
					if w == nil || w.n != r.Total {
						t.Fatalf("bucket %v total=%d want=%+v", r.Day.UTC(), r.Total, w)
					}
					aggtest.PtrAlmostEqual(t, r.Sum, w.s, 1e-9, r.Day.String())
					if i > 0 && !res.Rows[i-1].Day.Before(r.Day) {
						t.Fatal("date buckets not ascending")
					}
				}
			})
		}

		// 半小时偏移时区（Asia/Kolkata UTC+5:30）非整点输入回归测试
		t.Run("half_hour_offset_non_whole_hour_Asia_Kolkata", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			loc, err := time.LoadLocation("Asia/Kolkata")
			qbtest.AssertNoError(t, err)
			c := env.db.Collection(qbtest.UniqueIntegrationName("kolkata"))
			inputs := []time.Time{
				time.Date(2026, 3, 1, 10, 15, 0, 0, time.UTC), // 15:45 IST -> 15:00 IST (09:30Z)
				time.Date(2026, 3, 1, 10, 45, 0, 0, time.UTC), // 16:15 IST -> 16:00 IST (10:30Z)
			}
			docs := make([]any, len(inputs))
			for i, ts := range inputs {
				docs[i] = bson.D{{Key: "created_at", Value: ts}}
			}
			_, err = c.InsertMany(ctx, docs)
			qbtest.AssertNoError(t, err)

			data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(c))
			res, err := agg.NewMongoBuilder[mongoDayRow](data).
				GroupByDateWithTimeZone("created_at", "day", agg.TimeIntervalHour, "Asia/Kolkata").
				Count("total").Query(ctx)
			qbtest.AssertNoError(t, err)
			if len(res.Rows) != 2 {
				t.Fatalf("expected 2 distinct IST hour buckets, got %d: %+v", len(res.Rows), res.Rows)
			}
			for i, ts := range inputs {
				local := ts.In(loc)
				want := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, loc).UTC()
				if !res.Rows[i].Day.UTC().Equal(want) {
					t.Fatalf("bucket %d = %v, want %v", i, res.Rows[i].Day.UTC(), want)
				}
			}
		})
	})

	t.Run("MongoSpecific/Null_vs_missing_and_zero_row_padding", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		c := env.db.Collection(qbtest.UniqueIntegrationName("nulls"))
		docs := []any{
			bson.D{{Key: "g", Value: "a"}, {Key: "v", Value: 1}},
			bson.D{{Key: "g", Value: "a"}, {Key: "v", Value: 1.0}},
			bson.D{{Key: "g", Value: "a"}, {Key: "v", Value: nil}},
			bson.D{{Key: "g", Value: "a"}},
			bson.D{{Key: "g", Value: "b"}, {Key: "v", Value: nil}},
			bson.D{{Key: "g", Value: "b"}},
			bson.D{{Key: "g", Value: nil}, {Key: "v", Value: 5}},
			bson.D{{Key: "v", Value: 7}},
		}
		_, err := c.InsertMany(ctx, docs)
		qbtest.AssertNoError(t, err)
		data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(c))

		type row struct {
			G      string   `bson:"g"`
			N      int64    `bson:"n"`
			S      *float64 `bson:"s"`
			A      *float64 `bson:"a"`
			Mx     *float64 `bson:"mx"`
			SD     *float64 `bson:"sd"`
			CD     int64    `bson:"cd"`
			Nulls  int64    `bson:"nulls"`
			Exists int64    `bson:"exists"`
		}
		mk := func() agg.Builder[row] {
			return agg.NewMongoBuilder[row](data).Count("n").Sum("v", "s").Avg("v", "a").Max("v", "mx").
				SumDistinct("v", "sd").CountDistinct("v", "cd").
				CountIf("nulls", "v IS NULL", nil).CountIf("exists", "v EXISTS", nil)
		}
		res, err := mk().GroupBy("g", "g").Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 2 {
			t.Fatalf("groups=%d want 2", len(res.Rows))
		}
		a, b := res.Rows[0], res.Rows[1]
		if a.N != 4 || a.CD != 1 || a.Nulls != 2 || a.Exists != 2 || *a.S != 2 || *a.A != 1 || *a.Mx != 1 || *a.SD != 1 {
			t.Fatalf("group a unexpected %+v", *a)
		}
		if b.N != 2 || b.S == nil || *b.S != 0 || b.SD == nil || *b.SD != 0 || b.A != nil || b.Mx != nil || b.CD != 0 || b.Nulls != 2 {
			t.Fatalf("group b unexpected %+v", *b)
		}

		// 标量全空（过滤到 b）→ Sum 0，Avg nil
		sres, err := agg.NewMongoBuilder[row](data).SetFilter(bson.D{{Key: "g", Value: "b"}}).
			Count("n").Sum("v", "s").SumDistinct("v", "sd").Avg("v", "a").Query(ctx)
		qbtest.AssertNoError(t, err)
		if r := sres.Rows[0]; r.N != 2 || r.S == nil || *r.S != 0 || r.SD == nil || *r.SD != 0 || r.A != nil {
			t.Fatalf("scalar all-null unexpected %+v", *r)
		}

		// 标量无匹配 map 补行：返回非 nil 可写 map
		mres, err := agg.NewMongoBuilder[map[string]any](env.data).SetFilter(bson.D{{Key: "id", Value: -1}}).
			Count("total").Sum("amount", "s").Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(mres.Rows) != 1 || mres.Total != 1 || *mres.Rows[0] == nil {
			t.Fatalf("padded map row unexpected: %+v", mres)
		}
		(*mres.Rows[0])["writable"] = true
	})

	t.Run("MongoSpecific/Decode_and_runtime_errors", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		type badRow struct {
			Total string `bson:"total"`
		}
		_, err := agg.NewMongoBuilder[badRow](env.data).Count("total").Query(ctx)
		if err == nil || !strings.Contains(err.Error(), "decoding mongodb aggregate result") {
			t.Fatalf("want decode error, got %v", err)
		}

		type intAvgRow struct {
			A int `bson:"a"`
		}
		if _, err := agg.NewMongoBuilder[intAvgRow](env.data).Avg("quantity", "a").Query(ctx); err == nil {
			t.Fatal("expected decode error for float avg into int")
		}

		// $dateTrunc 作用在字符串字段上 -> 服务端报错
		_, err = agg.NewMongoBuilder[mongoDayRow](env.data).GroupByDate("sku", "day", agg.TimeIntervalDay).Count("total").Query(ctx)
		if err == nil || !(strings.Contains(err.Error(), "executing mongodb aggregate query") || strings.Contains(err.Error(), "counting mongodb aggregate groups")) {
			t.Fatalf("want server error for $dateTrunc on string, got %v", err)
		}

		// 非法过滤操作符（标量 + 分组）
		if _, err := agg.NewMongoBuilder[mongoRegionRow](env.data).SetFilter(bson.D{{Key: "id", Value: bson.D{{Key: "$bogus", Value: 1}}}}).
			Count("total").Query(ctx); err == nil {
			t.Fatal("want error for bogus scalar filter")
		}
		if _, err := agg.NewMongoBuilder[mongoRegionRow](env.data).SetFilter(bson.D{{Key: "id", Value: bson.D{{Key: "$bogus", Value: 1}}}}).
			GroupBy("region", "region").Count("total").Query(ctx); err == nil {
			t.Fatal("want error for bogus grouped filter")
		}

		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err = agg.NewMongoBuilder[mongoRegionRow](env.data).GroupBy("region", "region").Count("total").Query(cctx)
		qbtest.AssertErrorIs(t, err, context.Canceled)

		dctx, dcancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer dcancel()
		_, err = agg.NewMongoBuilder[mongoRegionRow](env.data).Count("total").Query(dctx)
		qbtest.AssertErrorIs(t, err, context.DeadlineExceeded)
	})
}
