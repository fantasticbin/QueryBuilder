//go:build integration

package agg

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/fantasticbin/QueryBuilder/v2/agg"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
)

// AggDoc 是 ES / Mongo / GORM 聚合集成测试共用的种子文档结构。
type AggDoc struct {
	ID         int      `json:"id" bson:"id" gorm:"column:id;primaryKey"`
	Region     *string  `json:"region,omitempty" bson:"region,omitempty" gorm:"column:region;size:32"`
	Channel    string   `json:"channel" bson:"channel" gorm:"column:channel;size:32"`
	Status     string   `json:"status" bson:"status" gorm:"column:status;size:32"`
	CustomerID string   `json:"customer_id" bson:"customer_id" gorm:"column:customer_id;size:32"`
	Amount     *float64 `json:"amount,omitempty" bson:"amount,omitempty" gorm:"column:amount"`
	Quantity   int      `json:"quantity" bson:"quantity" gorm:"column:quantity"`
	CreatedAt  string   `json:"created_at" bson:"created_at" gorm:"-"`
	Bio        string   `json:"bio" bson:"bio" gorm:"column:bio;size:128"`
	SKU        string   `json:"sku" bson:"sku" gorm:"column:sku;size:32"`
}

// GenericRow 承载跨后端通用聚合测试的分组结果行。
type GenericRow struct {
	Region  string   `json:"region" bson:"region" gorm:"column:region"`
	Channel string   `json:"channel" bson:"channel" gorm:"column:channel"`
	Total   int64    `json:"total" bson:"total" gorm:"column:total"`
	Sum     *float64 `json:"amount_sum" bson:"amount_sum" gorm:"column:amount_sum"`
	Avg     *float64 `json:"amount_avg" bson:"amount_avg" gorm:"column:amount_avg"`
	Min     *float64 `json:"amount_min" bson:"amount_min" gorm:"column:amount_min"`
	Max     *float64 `json:"amount_max" bson:"amount_max" gorm:"column:amount_max"`
	QtySum  *float64 `json:"qty_sum" bson:"qty_sum" gorm:"column:qty_sum"`
	QtyMin  *float64 `json:"qty_min" bson:"qty_min" gorm:"column:qty_min"`
	PaidCnt int64    `json:"paid_cnt" bson:"paid_cnt" gorm:"column:paid_cnt"`
	PaidSum *float64 `json:"paid_sum" bson:"paid_sum" gorm:"column:paid_sum"`
}

// GenericScalar 承载跨后端通用聚合测试的标量结果行。
type GenericScalar struct {
	Total  int64    `json:"total" bson:"total" gorm:"column:total"`
	Sum    *float64 `json:"amount_sum" bson:"amount_sum" gorm:"column:amount_sum"`
	Avg    *float64 `json:"amount_avg" bson:"amount_avg" gorm:"column:amount_avg"`
	Min    *float64 `json:"amount_min" bson:"amount_min" gorm:"column:amount_min"`
	Max    *float64 `json:"amount_max" bson:"amount_max" gorm:"column:amount_max"`
	QtySum *float64 `json:"qty_sum" bson:"qty_sum" gorm:"column:qty_sum"`
	QtyAvg *float64 `json:"qty_avg" bson:"qty_avg" gorm:"column:qty_avg"`
}

// IntDecodeRow 用于验证整型字段在各后端结果解码中的正确性。
type IntDecodeRow struct {
	Region string `json:"region" bson:"region" gorm:"column:region"`
	Total  int    `json:"total" bson:"total" gorm:"column:total"`
	Q      int64  `json:"q" bson:"q" gorm:"column:q"`
}

// ExpectedAgg 表示基于种子数据集在内存中计算的聚合期望值。
type ExpectedAgg struct {
	Total   int64
	Sum     float64
	N       int
	Min     float64
	Max     float64
	QtySum  float64
	QtyMin  float64
	PaidCnt int64
	PaidSum float64
}

// SuiteConfig 定义运行跨后端通用聚合集成套件所需的工厂与少量引擎语义差异配置。
type SuiteConfig struct {
	Docs                 []AggDoc
	NewRowBuilder        func() agg.Builder[GenericRow]
	NewNoMatchRowBuilder func() agg.Builder[GenericRow]
	NewAllNullRowBuilder func() agg.Builder[GenericRow]
	NewScalarBuilder     func() agg.Builder[GenericScalar]
	NewNoMatchScalar     func() agg.Builder[GenericScalar]
	NewMapBuilder        func() agg.Builder[map[string]any]
	NewIntRowBuilder     func() agg.Builder[IntDecodeRow]
	CloneRowBuilder      func(agg.Builder[GenericRow]) agg.Builder[GenericRow]
	GtDateValue          any
	QtyAvgTol            float64
	NoMatchScalarSumZero bool
	AllNullGroupSumZero  bool
	ExpectNonexistentErr bool
	CheckMapRow          func(t *testing.T, rows []*map[string]any, docs []AggDoc)
}

func PtrStr(s string) *string   { return &s }
func PtrF64(v float64) *float64 { return &v }

func Abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// SeedBaseTime 返回种子数据的基准 UTC 时间。
func SeedBaseTime() time.Time {
	return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
}

// MakeAggDocs 生成 36 条跨后端一致的聚合测试种子数据。
func MakeAggDocs() []AggDoc {
	base := SeedBaseTime()
	regions := []string{"east", "west", "north"}
	channels := []string{"web", "app"}
	docs := make([]AggDoc, 0, 36)
	for i := 1; i <= 36; i++ {
		region := regions[(i-1)%3]
		status := "pending"
		if i%2 == 1 {
			status = "paid"
		}
		d := AggDoc{
			ID:         i,
			Region:     PtrStr(region),
			Channel:    channels[(i-1)%2],
			Status:     status,
			CustomerID: fmt.Sprintf("c%02d", ((i-1)%8)+1),
			Amount:     PtrF64(float64(i) * 10.5),
			Quantity:   (i % 5) + 1,
			CreatedAt:  base.AddDate(0, 0, (i-1)%10).Format(time.RFC3339),
			Bio:        "loves aggregation queries",
			SKU:        fmt.Sprintf("sku-%d", ((i-1)%6)+1),
		}
		if i%9 == 0 {
			d.Amount = nil
		}
		if i%12 == 0 {
			d.Region = nil
		}
		docs = append(docs, d)
	}
	return docs
}

func DocsWithRegion(docs []AggDoc) []AggDoc {
	out := make([]AggDoc, 0, len(docs))
	for _, d := range docs {
		if d.Region != nil {
			out = append(out, d)
		}
	}
	return out
}

func FilterDocs(docs []AggDoc, pred func(AggDoc) bool) []AggDoc {
	out := make([]AggDoc, 0)
	for _, d := range docs {
		if pred(d) {
			out = append(out, d)
		}
	}
	return out
}

func Amounts(docs []AggDoc) []float64 {
	var out []float64
	for _, d := range docs {
		if d.Amount != nil {
			out = append(out, *d.Amount)
		}
	}
	return out
}

func SumFloat64(vals []float64) float64 {
	var s float64
	for _, v := range vals {
		s += v
	}
	return s
}

func UniqueCustomers(docs []AggDoc) int {
	set := make(map[string]struct{}, len(docs))
	for _, d := range docs {
		set[d.CustomerID] = struct{}{}
	}
	return len(set)
}

func UniqueAmounts(docs []AggDoc) float64 {
	set := make(map[float64]struct{}, len(docs))
	var s float64
	for _, d := range docs {
		if d.Amount == nil {
			continue
		}
		if _, ok := set[*d.Amount]; ok {
			continue
		}
		set[*d.Amount] = struct{}{}
		s += *d.Amount
	}
	return s
}

func ComputeAgg(docs []AggDoc) ExpectedAgg {
	e := ExpectedAgg{Min: math.Inf(1), Max: math.Inf(-1), QtyMin: math.Inf(1)}
	for _, d := range docs {
		e.Total++
		e.QtySum += float64(d.Quantity)
		e.QtyMin = math.Min(e.QtyMin, float64(d.Quantity))
		if d.Status == "paid" {
			e.PaidCnt++
		}
		if d.Amount != nil {
			a := *d.Amount
			e.Sum += a
			e.N++
			e.Min = math.Min(e.Min, a)
			e.Max = math.Max(e.Max, a)
			if d.Status == "paid" {
				e.PaidSum += a
			}
		}
	}
	return e
}

func GroupDocs(docs []AggDoc, fields ...string) map[string][]AggDoc {
	out := make(map[string][]AggDoc)
	for _, d := range docs {
		parts := make([]string, 0, len(fields))
		valid := true
		for _, f := range fields {
			switch f {
			case "region":
				if d.Region == nil {
					valid = false
					break
				}
				parts = append(parts, *d.Region)
			case "channel":
				parts = append(parts, d.Channel)
			}
		}
		if valid {
			k := strings.Join(parts, "|")
			out[k] = append(out[k], d)
		}
	}
	return out
}

func SortedKeys(groups map[string][]AggDoc, less func(a, b string) bool) []string {
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool { return less(keys[i], keys[j]) })
	return keys
}

func AlmostEqual(t testing.TB, got, want, tol float64, label string) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s: got=%v want=%v (tol=%v)", label, got, want, tol)
	}
}

func PtrAlmostEqual(t testing.TB, got *float64, want, tol float64, label string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %v", label, want)
	}
	AlmostEqual(t, *got, want, tol, label)
}

func attachFullMetrics(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
	return b.Count("total").Sum("amount", "amount_sum").Avg("amount", "amount_avg").
		Min("amount", "amount_min").Max("amount", "amount_max").
		Sum("quantity", "qty_sum").Min("quantity", "qty_min").
		CountIf("paid_cnt", "status = ?", "paid").SumIf("amount", "paid_sum", "status = ?", "paid")
}

func checkGenericRow(t testing.TB, label string, r *GenericRow, e ExpectedAgg) {
	t.Helper()
	if r.Total != e.Total || r.PaidCnt != e.PaidCnt {
		t.Fatalf("%s: total=%d/%d paid=%d/%d", label, r.Total, e.Total, r.PaidCnt, e.PaidCnt)
	}
	PtrAlmostEqual(t, r.Sum, e.Sum, 1e-6, label+".sum")
	PtrAlmostEqual(t, r.Avg, e.Sum/float64(e.N), 1e-6, label+".avg")
	PtrAlmostEqual(t, r.Min, e.Min, 1e-9, label+".min")
	PtrAlmostEqual(t, r.Max, e.Max, 1e-9, label+".max")
	PtrAlmostEqual(t, r.QtySum, e.QtySum, 1e-9, label+".qty_sum")
	PtrAlmostEqual(t, r.QtyMin, e.QtyMin, 1e-9, label+".qty_min")
	PtrAlmostEqual(t, r.PaidSum, e.PaidSum, 1e-6, label+".paid_sum")
}

// RunGenericSuite 在任意后端（ES / Mongo / MySQL / PostgreSQL）上运行跨源一致的聚合集成测试套件。
func RunGenericSuite(t *testing.T, cfg SuiteConfig) {
	t.Helper()
	if cfg.QtyAvgTol == 0 {
		cfg.QtyAvgTol = 1e-9
	}

	all := cfg.Docs
	expR := GroupDocs(all, "region")
	exp2 := GroupDocs(all, "region", "channel")
	keysOf := func(rows []*GenericRow) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.Region + "|" + r.Channel
		}
		return out
	}

	t.Run("Metrics/Scalar_all", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewScalarBuilder().
			Count("total").Sum("amount", "amount_sum").Avg("amount", "amount_avg").
			Min("amount", "amount_min").Max("amount", "amount_max").
			Sum("quantity", "qty_sum").Avg("quantity", "qty_avg").
			SetLimit(7).SetStart(3). // 无分组时分页应被忽略
			Query(t.Context())
		qbtest.AssertNoError(t, err)
		if res.Total != 1 || len(res.Rows) != 1 {
			t.Fatalf("scalar total=%d rows=%d", res.Total, len(res.Rows))
		}
		r, e := res.Rows[0], ComputeAgg(all)
		if r.Total != e.Total {
			t.Fatalf("total=%d want=%d", r.Total, e.Total)
		}
		PtrAlmostEqual(t, r.Sum, e.Sum, 1e-6, "sum")
		PtrAlmostEqual(t, r.Avg, e.Sum/float64(e.N), 1e-6, "avg")
		PtrAlmostEqual(t, r.Min, e.Min, 1e-9, "min")
		PtrAlmostEqual(t, r.Max, e.Max, 1e-9, "max")
		PtrAlmostEqual(t, r.QtySum, e.QtySum, 1e-9, "qty_sum")
		PtrAlmostEqual(t, r.QtyAvg, e.QtySum/float64(e.Total), cfg.QtyAvgTol, "qty_avg")
	})

	t.Run("GroupBy/Single_full_metrics", func(t *testing.T) {
		t.Parallel()
		res, err := attachFullMetrics(cfg.NewRowBuilder().GroupBy("region", "region")).SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != len(expR) || res.Total != int64(len(expR)) {
			t.Fatalf("rows=%d total=%d want=%d", len(res.Rows), res.Total, len(expR))
		}
		for _, r := range res.Rows {
			checkGenericRow(t, r.Region, r, ComputeAgg(expR[r.Region]))
		}
		if !sort.SliceIsSorted(res.Rows, func(i, j int) bool { return res.Rows[i].Region < res.Rows[j].Region }) {
			t.Fatal("default group order not ascending")
		}
	})

	t.Run("GroupBy/Multi_field", func(t *testing.T) {
		t.Parallel()
		res, err := attachFullMetrics(cfg.NewRowBuilder().GroupBy("region", "region").GroupByDesc("channel", "channel")).
			SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != len(exp2) || res.Total != int64(len(exp2)) {
			t.Fatalf("rows=%d total=%d want=%d", len(res.Rows), res.Total, len(exp2))
		}
		for i, r := range res.Rows {
			checkGenericRow(t, r.Region+"|"+r.Channel, r, ComputeAgg(exp2[r.Region+"|"+r.Channel]))
			if i > 0 {
				p := res.Rows[i-1]
				if p.Region > r.Region || (p.Region == r.Region && p.Channel < r.Channel) {
					t.Fatalf("order region asc/channel desc violated at %d", i)
				}
			}
		}
	})

	orderCases := []struct {
		name  string
		apply func(agg.Builder[GenericRow]) agg.Builder[GenericRow]
		less  func(a, b string) bool
	}{
		{
			name:  "metric_desc",
			apply: func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.OrderByDesc("amount_sum") },
			less:  func(a, b string) bool { return ComputeAgg(exp2[a]).Sum > ComputeAgg(exp2[b]).Sum },
		},
		{
			name: "metric_asc_then_group_desc",
			apply: func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
				return b.OrderBy("total").OrderByDesc("region")
			},
			less: func(a, b string) bool {
				ea, eb := ComputeAgg(exp2[a]), ComputeAgg(exp2[b])
				if ea.Total != eb.Total {
					return ea.Total < eb.Total
				}
				ra, rb := strings.Split(a, "|")[0], strings.Split(b, "|")[0]
				if ra != rb {
					return ra > rb
				}
				return strings.Split(a, "|")[1] > strings.Split(b, "|")[1]
			},
		},
		{
			name:  "group_nonprefix_channel_asc",
			apply: func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.OrderBy("channel") },
			less: func(a, b string) bool {
				ca, cb := strings.Split(a, "|")[1], strings.Split(b, "|")[1]
				if ca != cb {
					return ca < cb
				}
				return strings.Split(a, "|")[0] < strings.Split(b, "|")[0]
			},
		},
		{
			name: "group_desc_then_metric",
			apply: func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
				return b.OrderByDesc("region").OrderByDesc("amount_max")
			},
			less: func(a, b string) bool {
				ra, rb := strings.Split(a, "|")[0], strings.Split(b, "|")[0]
				if ra != rb {
					return ra > rb
				}
				return ComputeAgg(exp2[a]).Max > ComputeAgg(exp2[b]).Max
			},
		},
	}
	for _, oc := range orderCases {
		t.Run("Order/"+oc.name, func(t *testing.T) {
			t.Parallel()
			b := attachFullMetrics(cfg.NewRowBuilder().GroupBy("region", "region").GroupByDesc("channel", "channel"))
			res, err := oc.apply(b).SetLimit(100).Query(t.Context())
			qbtest.AssertNoError(t, err)
			qbtest.AssertStringSliceEqual(t, keysOf(res.Rows), SortedKeys(exp2, oc.less))
		})
	}

	havingCases := []struct {
		name string
		expr func(agg.Builder[GenericRow]) agg.Builder[GenericRow]
		pred func(ExpectedAgg) bool
	}{
		{"gt", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("total > ?", 10) }, func(e ExpectedAgg) bool { return e.Total > 10 }},
		{"gte_float", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("amount_sum >= ?", 2000.0) }, func(e ExpectedAgg) bool { return e.Sum >= 2000 }},
		{"lt", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("amount_max < ?", 370) }, func(e ExpectedAgg) bool { return e.Max < 370 }},
		{"lte", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("amount_min <= ?", 10.5) }, func(e ExpectedAgg) bool { return e.Min <= 10.5 }},
		{"eq", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("total = ?", 12) }, func(e ExpectedAgg) bool { return e.Total == 12 }},
		{"ne", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("total != ?", 12) }, func(e ExpectedAgg) bool { return e.Total != 12 }},
		{"and_combo", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.Having("total >= ?", 11).Having("paid_sum > ?", 900)
		}, func(e ExpectedAgg) bool { return e.Total >= 11 && e.PaidSum > 900 }},
		{"AddHaving_struct_int", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.AddHaving(agg.Having{Alias: "qty_sum", Op: agg.Gt, Value: int64(35)})
		}, func(e ExpectedAgg) bool { return e.QtySum > 35 }},
		{"none_match", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] { return b.Having("total > ?", 1000) }, func(ExpectedAgg) bool { return false }},
	}
	for _, hc := range havingCases {
		t.Run("Having/"+hc.name, func(t *testing.T) {
			t.Parallel()
			res, err := hc.expr(attachFullMetrics(cfg.NewRowBuilder().GroupBy("region", "region"))).SetNeedTotal(true).Query(t.Context())
			qbtest.AssertNoError(t, err)
			want := make([]string, 0)
			for k, docs := range expR {
				if hc.pred(ComputeAgg(docs)) {
					want = append(want, k)
				}
			}
			sort.Strings(want)
			got := make([]string, len(res.Rows))
			for i, r := range res.Rows {
				got[i] = r.Region
			}
			qbtest.AssertStringSliceEqual(t, got, want)
			if res.Total != int64(len(want)) {
				t.Fatalf("total=%d want=%d", res.Total, len(want))
			}
		})
	}

	pageCases := []struct {
		start, limit uint32
		order        bool
	}{{0, 2, false}, {2, 2, false}, {4, 2, false}, {5, 10, false}, {6, 2, false}, {100, 5, false}, {1, 3, true}, {6, 3, true}}
	for _, pc := range pageCases {
		t.Run(fmt.Sprintf("Page/start%d_limit%d_metricOrder%v", pc.start, pc.limit, pc.order), func(t *testing.T) {
			t.Parallel()
			b := attachFullMetrics(cfg.NewRowBuilder().GroupBy("region", "region").GroupBy("channel", "channel"))
			less := func(a, b string) bool { return a < b }
			if pc.order {
				b = b.OrderByDesc("amount_sum")
				less = func(a, c string) bool { return ComputeAgg(exp2[a]).Sum > ComputeAgg(exp2[c]).Sum }
			}
			res, err := b.SetStart(pc.start).SetLimit(pc.limit).SetNeedTotal(true).Query(t.Context())
			qbtest.AssertNoError(t, err)
			full := SortedKeys(exp2, less)
			lo := min(int(pc.start), len(full))
			hi := min(int(pc.start+pc.limit), len(full))
			qbtest.AssertStringSliceEqual(t, keysOf(res.Rows), full[lo:hi])
			if res.Total != int64(len(full)) {
				t.Fatalf("total=%d want=%d", res.Total, len(full))
			}
		})
	}

	t.Run("Page/NeedTotal_false", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewRowBuilder().GroupBy("region", "region").Count("total").SetLimit(2).SetNeedTotal(false).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 2 || res.Total != 0 {
			t.Fatalf("expected 2 rows and Total=0 when needTotal=false, got rows=%d total=%d", len(res.Rows), res.Total)
		}
	})

	t.Run("Page/Limit_max_5000", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewRowBuilder().GroupBy("region", "region").Count("total").SetLimit(5000).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != len(expR) {
			t.Fatalf("rows=%d want=%d", len(res.Rows), len(expR))
		}
	})

	t.Run("Spec/SetSpec_struct", func(t *testing.T) {
		t.Parallel()
		spec := agg.Spec{
			Groups:  []agg.Group{{Field: "region", Alias: "region"}},
			Metrics: []agg.Metric{{Func: agg.Count, Alias: "total"}, {Func: agg.Sum, Field: "amount", Alias: "amount_sum"}},
			Orders:  []agg.Order{{Alias: "amount_sum", Descending: true}},
			Havings: []agg.Having{{Alias: "total", Op: agg.Gte, Value: 11}},
			Start:   1,
			Limit:   1,
		}
		res, err := cfg.NewRowBuilder().SetSpec(spec).SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)
		var keys []string
		for k, d := range expR {
			if ComputeAgg(d).Total >= 11 {
				keys = append(keys, k)
			}
		}
		sort.Slice(keys, func(i, j int) bool { return ComputeAgg(expR[keys[i]]).Sum > ComputeAgg(expR[keys[j]]).Sum })
		if len(res.Rows) != 1 || res.Rows[0].Region != keys[1] || res.Total != int64(len(keys)) {
			t.Fatalf("got rows=%+v total=%d want %s of %v", res.Rows, res.Total, keys[1], keys)
		}
	})

	condCases := []struct {
		name string
		mk   func(agg.Builder[GenericRow]) agg.Builder[GenericRow]
		pred func(AggDoc) bool
	}{
		{"in", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "customer_id IN ?", []string{"c01", "c02"})
		}, func(d AggDoc) bool { return d.CustomerID == "c01" || d.CustomerID == "c02" }},
		{"not_in", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "channel NOT IN ?", []string{"web"})
		}, func(d AggDoc) bool { return d.Channel != "web" }},
		{"between", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "quantity BETWEEN ? AND ?", agg.Range{Start: 2, End: 4})
		}, func(d AggDoc) bool { return d.Quantity >= 2 && d.Quantity <= 4 }},
		{"like", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "sku LIKE ?", "sku-_")
		}, func(d AggDoc) bool { return strings.HasPrefix(d.SKU, "sku-") && len(d.SKU) == 5 }},
		{"not_like", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "customer_id NOT LIKE ?", "c0%")
		}, func(d AggDoc) bool { return !strings.HasPrefix(d.CustomerID, "c0") }},
		{"is_null", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "amount IS NULL", nil)
		}, func(d AggDoc) bool { return d.Amount == nil }},
		{"exists", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "amount EXISTS", nil)
		}, func(d AggDoc) bool { return d.Amount != nil }},
		{"gt_date", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "created_at > ?", cfg.GtDateValue)
		}, func(d AggDoc) bool { return d.CreatedAt > "2026-01-05T12:00:00Z" }},
		{"ne", func(b agg.Builder[GenericRow]) agg.Builder[GenericRow] {
			return b.CountIf("paid_cnt", "status <> ?", "paid")
		}, func(d AggDoc) bool { return d.Status != "paid" }},
	}
	for _, cc := range condCases {
		t.Run("Cond/"+cc.name, func(t *testing.T) {
			t.Parallel()
			res, err := cc.mk(cfg.NewRowBuilder().Count("total")).Query(t.Context())
			qbtest.AssertNoError(t, err)
			var want int64
			for _, d := range all {
				if cc.pred(d) {
					want++
				}
			}
			if res.Rows[0].PaidCnt != want {
				t.Fatalf("got=%d want=%d", res.Rows[0].PaidCnt, want)
			}
		})
	}

	t.Run("Cond/AvgIf_MinIf_MaxIf", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewRowBuilder().GroupBy("region", "region").
			AvgIf("amount", "amount_avg", "channel = ?", "app").
			MinIf("amount", "amount_min", "channel = ?", "app").
			MaxIf("amount", "amount_max", "quantity >= ?", 3).Query(t.Context())
		qbtest.AssertNoError(t, err)
		for _, r := range res.Rows {
			app := ComputeAgg(FilterDocs(expR[r.Region], func(d AggDoc) bool { return d.Channel == "app" }))
			q := ComputeAgg(FilterDocs(expR[r.Region], func(d AggDoc) bool { return d.Quantity >= 3 }))
			PtrAlmostEqual(t, r.Avg, app.Sum/float64(app.N), 1e-6, "avgIf")
			PtrAlmostEqual(t, r.Min, app.Min, 1e-9, "minIf")
			PtrAlmostEqual(t, r.Max, q.Max, 1e-9, "maxIf")
		}
	})

	t.Run("Empty/NoMatch_scalar", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewNoMatchScalar().
			Count("total").Sum("amount", "amount_sum").Avg("amount", "amount_avg").
			Min("amount", "amount_min").Max("amount", "amount_max").Query(t.Context())
		qbtest.AssertNoError(t, err)
		if res.Total != 1 || len(res.Rows) != 1 {
			t.Fatalf("no-match scalar total=%d rows=%d", res.Total, len(res.Rows))
		}
		r := res.Rows[0]
		if r.Total != 0 || r.Avg != nil || r.Min != nil || r.Max != nil {
			t.Fatalf("unexpected no-match scalar %+v", r)
		}
		if cfg.NoMatchScalarSumZero {
			PtrAlmostEqual(t, r.Sum, 0, 0, "no-match sum")
		} else if r.Sum != nil {
			t.Fatalf("expected nil no-match sum, got %v", *r.Sum)
		}
	})

	t.Run("Empty/AllNull_field_in_group", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewAllNullRowBuilder().
			GroupBy("channel", "channel").Count("total").Sum("amount", "amount_sum").
			Avg("amount", "amount_avg").Max("amount", "amount_max").Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 2 {
			t.Fatalf("expected 2 channel groups, got %d", len(res.Rows))
		}
		for _, r := range res.Rows {
			if r.Total == 0 || r.Avg != nil || r.Max != nil {
				t.Fatalf("unexpected all-null group %+v", r)
			}
			if cfg.AllNullGroupSumZero {
				PtrAlmostEqual(t, r.Sum, 0, 0, "all-null group sum")
			} else if r.Sum != nil {
				t.Fatalf("expected nil all-null group sum, got %v", *r.Sum)
			}
		}
	})

	t.Run("Empty/NoMatch_grouped", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewNoMatchRowBuilder().
			GroupBy("region", "region").Count("total").Having("total > ?", 0).OrderByDesc("total").
			SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 0 || res.Total != 0 {
			t.Fatalf("rows=%d total=%d want 0/0", len(res.Rows), res.Total)
		}
	})

	t.Run("Empty/Nonexistent_field", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewMapBuilder().Count("total").Sum("ghost", "s").Avg("ghost", "a").Query(t.Context())
		if cfg.ExpectNonexistentErr {
			if err == nil {
				t.Fatal("expected SQL error for nonexistent column")
			}
			return
		}
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 1 || res.Total != 1 {
			t.Fatalf("expected 1 row with total=1, got %+v", res)
		}
		row := *res.Rows[0]
		if fmt.Sprint(row["total"]) != fmt.Sprint(len(all)) {
			t.Fatalf("expected total=%d on unmapped field query, got %v", len(all), row["total"])
		}
		if row["a"] != nil {
			t.Fatalf("expected nil avg on nonexistent field, got %v", row["a"])
		}
	})

	t.Run("Decode/map_and_int_rows", func(t *testing.T) {
		t.Parallel()
		mapRes, err := cfg.NewMapBuilder().
			GroupBy("region", "region").GroupByDate("created_at", "day", agg.TimeIntervalMonth).
			Count("total").Sum("quantity", "q").Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(mapRes.Rows) != len(expR) {
			t.Fatalf("map rows=%d want=%d", len(mapRes.Rows), len(expR))
		}
		if cfg.CheckMapRow != nil {
			cfg.CheckMapRow(t, mapRes.Rows, all)
		}

		intRes, err := cfg.NewIntRowBuilder().
			GroupBy("region", "region").Count("total").Sum("quantity", "q").Query(t.Context())
		qbtest.AssertNoError(t, err)
		for _, r := range intRes.Rows {
			e := ComputeAgg(expR[r.Region])
			if int64(r.Total) != e.Total || r.Q != int64(e.QtySum) {
				t.Fatalf("int decode %s: got %+v want total=%d q=%v", r.Region, r, e.Total, e.QtySum)
			}
		}
	})

	t.Run("Hooks/Before_After_Middleware_order_live", func(t *testing.T) {
		t.Parallel()
		type ck struct{}
		var mu sync.Mutex
		var trail []string
		add := func(s string) {
			mu.Lock()
			trail = append(trail, s)
			mu.Unlock()
		}
		var afterRes *agg.Result[GenericRow]
		b := cfg.NewRowBuilder().GroupBy("region", "region").Count("total")
		b.SetBeforeHook(func(c context.Context) context.Context {
			add("before")
			return context.WithValue(c, ck{}, "v")
		}).SetAfterHook(func(c context.Context, r *agg.Result[GenericRow], err error) {
			add(fmt.Sprintf("after:%v:%v", c.Value(ck{}), err))
			afterRes = r
		}).Use(func(c context.Context, q agg.Querier[GenericRow], next agg.Handler[GenericRow]) (*agg.Result[GenericRow], error) {
			add("m1:" + fmt.Sprint(c.Value(ck{})) + ":" + q.Meta().QueryMode())
			r, err := next(c)
			add("m1-out")
			return r, err
		}).Use(func(c context.Context, _ agg.Querier[GenericRow], next agg.Handler[GenericRow]) (*agg.Result[GenericRow], error) {
			add("m2")
			r, err := next(c)
			if err == nil {
				r.Total += 1000
			}
			return r, err
		})

		res, err := b.SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertStringSliceEqual(t, trail, []string{"before", "m1:v:aggregate", "m2", "m1-out", "after:v:<nil>"})
		if res.Total != 1003 || afterRes != res || b.Meta().StartTime.IsZero() {
			t.Fatalf("unexpected live hook result: total=%d startTime=%v", res.Total, b.Meta().StartTime)
		}
	})

	t.Run("Clone/independent_and_race", func(t *testing.T) {
		t.Parallel()
		var mwCalls sync.Map
		base := cfg.NewRowBuilder().GroupBy("region", "region").Count("total").Sum("amount", "amount_sum")
		base.Use(func(c context.Context, q agg.Querier[GenericRow], n agg.Handler[GenericRow]) (*agg.Result[GenericRow], error) {
			mwCalls.Store(len(q.Meta().Spec.Metrics), true)
			return n(c)
		})

		ctx := t.Context()
		wantMax := ComputeAgg(all).Max
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for i := range 16 {
			wg.Go(func() {
				b := cfg.CloneRowBuilder(base)
				switch i % 4 {
				case 1:
					b = b.Max("amount", "amount_max").OrderByDesc("amount_max")
				case 2:
					b = b.Having("total > ?", 11)
				case 3:
					b = b.SetStart(1).SetLimit(1)
				}
				res, err := b.SetNeedTotal(true).Query(ctx)
				if err != nil {
					errs <- err
					return
				}
				switch i % 4 {
				case 0:
					if len(res.Rows) != 3 {
						errs <- fmt.Errorf("clone0 rows=%d", len(res.Rows))
					}
				case 1:
					if len(res.Rows) == 0 || res.Rows[0].Max == nil || *res.Rows[0].Max != wantMax {
						errs <- fmt.Errorf("clone1 max order wrong: %+v", res.Rows)
					}
				case 2:
					for _, r := range res.Rows {
						if r.Total <= 11 {
							errs <- fmt.Errorf("clone2 having violated: %+v", r)
						}
					}
				case 3:
					if len(res.Rows) != 1 || res.Total != 3 {
						errs <- fmt.Errorf("clone3 page rows=%d total=%d", len(res.Rows), res.Total)
					}
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if m := base.Meta().Spec; len(m.Metrics) != 2 || len(m.Havings) != 0 || len(m.Orders) != 0 {
			t.Fatalf("base mutated by clones: %+v", m)
		}
		if _, ok := mwCalls.Load(3); !ok {
			t.Fatal("middleware was not copied into clone")
		}
	})

	t.Run("SumDistinct/via_generic_Spec", func(t *testing.T) {
		t.Parallel()
		res, err := cfg.NewRowBuilder().
			SetSpec(agg.Spec{Metrics: []agg.Metric{{Func: agg.Sum, Field: "amount", Alias: "amount_sum", Distinct: true}}}).
			Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 1 {
			t.Fatalf("expected 1 row, got %d", len(res.Rows))
		}
		PtrAlmostEqual(t, res.Rows[0].Sum, UniqueAmounts(all), 1e-6, "sum_distinct")
	})
}
