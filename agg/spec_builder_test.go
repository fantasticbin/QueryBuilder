package agg

import (
	"reflect"
	"testing"

	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
)

func TestSpecBuilder_AllMethodsAndDefaults(t *testing.T) {
	t.Parallel()

	t.Run("all_dsl_methods", func(t *testing.T) {
		t.Parallel()
		paid := conditionFromExpression("status = ?", "paid")
		sb := NewSpecBuilder(Spec{})
		sb.GroupBy("region", "region").
			GroupByDesc("tier", "tier").
			GroupByDate("created_at", "day", TimeIntervalDay).
			GroupByDateWithTimeZone("updated_at", "hour", TimeIntervalHour, "Asia/Shanghai").
			AddGroup(Group{Field: "channel", Alias: "channel"}).
			Count("total").
			CountIf("paid_total", "status = ?", "paid").
			CountDistinct("customer_id", "buyers").
			CountDistinctIf("customer_id", "paid_buyers", "status = ?", "paid").
			Sum("amount", "amount_sum").
			SumIf("amount", "paid_sum", "status = ?", "paid").
			SumDistinct("amount", "unique_sum").
			SumDistinctIf("amount", "unique_paid_sum", "status = ?", "paid").
			Avg("amount", "amount_avg").
			AvgIf("amount", "paid_avg", "status = ?", "paid").
			Min("amount", "amount_min").
			MinIf("amount", "paid_min", "status = ?", "paid").
			Max("amount", "amount_max").
			MaxIf("amount", "paid_max", "status = ?", "paid").
			Metric(Sum, "tax", "tax_sum").
			MetricIf(Avg, "tax", "paid_tax_avg", "status = ?", "paid").
			MetricWhere(Sum, "fee", "paid_fee", paid).
			AddMetric(Metric{Func: Max, Field: "fee", Alias: "max_fee"}).
			OrderBy("region").
			OrderByDesc("paid_sum").
			AddOrder(Order{Alias: "total", Descending: true}).
			Having("paid_sum >= ?", 100).
			AddHaving(Having{Alias: "total", Op: Gt, Value: 1}).
			SetStart(10).
			SetLimit(25)

		got := sb.Spec()
		qbtest.AssertNoError(t, validateSpec(normalizeSpec(got)))
		if len(got.Groups) != 5 || len(got.Metrics) != 18 || len(got.Orders) != 3 || len(got.Havings) != 2 || got.Start != 10 || got.Limit != 25 {
			t.Fatalf("unexpected built spec: %#v", got)
		}

		// 覆盖 SetGroups / SetMetrics / SetOrders / SetHavings / SetSpec 整体替换语义
		sb.SetGroups(Group{Field: "region", Alias: "region"}).
			SetMetrics(Metric{Func: Count, Alias: "cnt"}).
			SetOrders(Order{Alias: "cnt", Descending: true}).
			SetHavings(Having{Alias: "cnt", Op: Gte, Value: 3})
		wantReplaced := Spec{
			Groups:  []Group{{Field: "region", Alias: "region"}},
			Metrics: []Metric{{Func: Count, Alias: "cnt"}},
			Orders:  []Order{{Alias: "cnt", Descending: true}},
			Havings: []Having{{Alias: "cnt", Op: Gte, Value: 3}},
			Start:   10,
			Limit:   25,
		}
		if replaced := sb.Spec(); !reflect.DeepEqual(replaced, wantReplaced) {
			t.Fatalf("replaced spec = %#v, want %#v", replaced, wantReplaced)
		}

		sb.SetSpec(Spec{Metrics: []Metric{{Func: Count, Alias: "scalar_cnt"}}, Limit: 50, Start: 5})
		if scalar := sb.Spec(); scalar.Limit != 0 || scalar.Start != 0 || len(scalar.Groups) != 0 {
			t.Fatalf("SetSpec should normalize scalar spec pagination, got %#v", scalar)
		}
	})

	t.Run("default_limit_and_scalar_reset", func(t *testing.T) {
		t.Parallel()
		sb := NewSpecBuilder(Spec{})
		sb.SetStart(15).SetLimit(25).GroupBy("region", "region").Count("total")
		if got := sb.Spec(); got.Start != 15 || got.Limit != 25 {
			t.Fatalf("expected configured start=15 limit=25, got %+v", got)
		}

		sb.SetGroups()
		if got := sb.Spec(); got.Start != 0 || got.Limit != 0 {
			t.Fatalf("clearing groups must reset start/limit to 0, got %+v", got)
		}

		sb.GroupBy("region", "region")
		if got := sb.Spec(); got.Limit != defaultLimit {
			t.Fatalf("adding group when limit=0 must apply defaultLimit %d, got %d", defaultLimit, got.Limit)
		}
	})
}

func TestSpecBuilder_DefensiveCopyIsolation(t *testing.T) {
	t.Parallel()

	statuses := []string{"paid", "settled"}
	window := &Range{Start: 10, End: 20}
	initial := Spec{
		Groups:  make([]Group, 1, 2),
		Metrics: make([]Metric, 2, 3),
		Orders:  []Order{{Alias: "region"}},
		Havings: []Having{{Alias: "total", Op: Gte, Value: 1}},
	}
	initial.Groups[0] = Group{Field: "region", Alias: "region"}
	initial.Metrics[0] = Metric{Func: Count, Alias: "total", Condition: &Condition{Field: "status", Op: In, Value: statuses}}
	initial.Metrics[1] = Metric{Func: Sum, Field: "amount", Alias: "mid", Condition: &Condition{Field: "amount", Op: Between, Value: window}}

	sb := NewSpecBuilder(initial)
	sb.GroupBy("tier", "tier").Sum("amount", "amount_sum")

	// 验证底层数组未发生越界覆盖，且修改输入不影响 SpecBuilder
	if initial.Groups[:2][1] != (Group{}) || initial.Metrics[:3][2] != (Metric{}) {
		t.Fatalf("SpecBuilder append mutated caller backing arrays")
	}
	initial.Groups[0].Alias = "mutated_initial"
	statuses[0] = "refunded"
	window.Start = 99

	built := sb.Spec()
	if len(built.Groups) != 2 || len(built.Metrics) != 3 || built.Limit != defaultLimit {
		t.Fatalf("unexpected built spec: %#v", built)
	}
	if built.Groups[0].Alias != "region" ||
		built.Metrics[0].Condition.Value.([]string)[0] != "paid" ||
		built.Metrics[1].Condition.Value.(*Range).Start != 10 {
		t.Fatalf("SpecBuilder shared state with initial spec: %#v", built)
	}

	// 原地修改返回的副本，不应污染 SpecBuilder 内部状态
	built.Groups[0].Alias = "changed"
	built.Metrics[0].Alias = "changed"
	built.Metrics[0].Condition.Value.([]string)[0] = "changed"
	built.Metrics[1].Condition.Value.(*Range).Start = 77
	built.Orders[0].Alias = "changed"
	built.Havings[0].Alias = "changed"

	fresh := sb.Spec()
	if fresh.Groups[0].Alias != "region" ||
		fresh.Metrics[0].Alias != "total" ||
		fresh.Metrics[0].Condition.Value.([]string)[0] != "paid" ||
		fresh.Metrics[1].Condition.Value.(*Range).Start != 10 ||
		fresh.Orders[0].Alias != "region" ||
		fresh.Havings[0].Alias != "total" {
		t.Fatalf("SpecBuilder.Spec() leaked mutable references: %#v", fresh)
	}
}
