package agg

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
)

func TestOperatorAndFuncString(t *testing.T) {
	t.Parallel()

	opCases := []struct {
		op   Operator
		want string
	}{
		{Eq, "eq"}, {Ne, "ne"}, {Gt, "gt"}, {Gte, "gte"}, {Lt, "lt"}, {Lte, "lte"},
		{In, "in"}, {NotIn, "not_in"}, {Between, "between"},
		{Exists, "exists"}, {NotExists, "not_exists"}, {IsNull, "is_null"}, {IsNotNull, "is_not_null"},
		{Like, "like"}, {NotLike, "not_like"},
		{Operator(0), "unknown"}, {Operator(255), "unknown"},
	}
	for _, tc := range opCases {
		if got := tc.op.String(); got != tc.want {
			t.Errorf("Operator(%d).String() = %q, want %q", tc.op, got, tc.want)
		}
	}

	funcCases := []struct {
		fn   Func
		want string
	}{
		{Count, "count"}, {Sum, "sum"}, {Avg, "avg"}, {Min, "min"}, {Max, "max"},
		{Func(0), "unknown"}, {Func(255), "unknown"},
	}
	for _, tc := range funcCases {
		if got := tc.fn.String(); got != tc.want {
			t.Errorf("Func(%d).String() = %q, want %q", tc.fn, got, tc.want)
		}
	}

	if got := (Meta{}).QueryMode(); got != "aggregate" {
		t.Fatalf("Meta.QueryMode() = %q, want aggregate", got)
	}
}

func TestSpec_Clone(t *testing.T) {
	t.Parallel()

	var nilSlice []string
	var nilRange *Range
	valRange := Range{Start: 1, End: 5}
	ptrRange := &Range{Start: 10, End: 20}
	items := []string{"a", "b"}

	orig := Spec{
		Groups: []Group{{Field: "region", Alias: "region"}},
		Metrics: []Metric{
			{Func: Count, Alias: "c1", Condition: &Condition{Field: "f", Op: In, Value: items}},
			{Func: Count, Alias: "c2", Condition: &Condition{Field: "f", Op: In, Value: nilSlice}},
			{Func: Count, Alias: "c3", Condition: &Condition{Field: "f", Op: Between, Value: ptrRange}},
			{Func: Count, Alias: "c4", Condition: &Condition{Field: "f", Op: Between, Value: nilRange}},
			{Func: Count, Alias: "c5", Condition: &Condition{Field: "f", Op: Between, Value: valRange}},
			{Func: Count, Alias: "c6", Condition: &Condition{Field: "f", Op: Eq, Value: "x"}},
		},
		Orders:  []Order{{Alias: "region"}},
		Havings: []Having{{Alias: "c1", Op: Gte, Value: 1}},
	}

	cloned := orig.Clone()
	items[0] = "mutated"
	ptrRange.Start = 999
	orig.Groups[0].Alias = "mutated"
	orig.Orders[0].Alias = "mutated"
	orig.Havings[0].Alias = "mutated"

	if cloned.Groups[0].Alias != "region" ||
		cloned.Orders[0].Alias != "region" ||
		cloned.Havings[0].Alias != "c1" ||
		cloned.Metrics[0].Condition.Value.([]string)[0] != "a" ||
		cloned.Metrics[2].Condition.Value.(*Range).Start != 10 ||
		cloned.Metrics[3].Condition.Value.(*Range) != nil ||
		cloned.Metrics[4].Condition.Value.(Range) != valRange ||
		cloned.Metrics[5].Condition.Value != "x" {
		t.Fatalf("Spec.Clone did not deep copy cleanly: %#v", cloned)
	}
}

func TestAnalyzeSpec(t *testing.T) {
	t.Parallel()

	if PlanFlags(PlanHasDateGroups).Has(0) {
		t.Fatal("PlanFlags.Has(0) must be false")
	}

	richSpec := normalizeSpec(Spec{
		Groups: []Group{{Field: "created_at", Alias: "created_week", Interval: TimeIntervalWeek}},
		Metrics: []Metric{
			{Func: Count, Alias: "total", Condition: conditionPtr(conditionFromExpression("status IN ?", []string{"paid"}))},
			{Func: Sum, Field: "amount", Alias: "unique_amount", Distinct: true},
		},
		Orders:  []Order{{Alias: "unique_amount", Descending: true}},
		Havings: []Having{{Alias: "total", Op: Gte, Value: 1}},
	})

	gormPlan := AnalyzeSpec(core.Gorm, richSpec)
	wantBase := PlanHasDateGroups | PlanHasDistinctMetrics | PlanHasConditionalMetrics | PlanHasDialectDateBuckets
	if gormPlan.Flags != wantBase || !gormPlan.Has(PlanHasDialectDateBuckets) {
		t.Fatalf("unexpected gorm plan: %+v", gormPlan)
	}
	if len(gormPlan.Notes) != 1 || !strings.Contains(gormPlan.Notes[0], "week and quarter") {
		t.Fatalf("expected week/quarter note on gorm plan, got %+v", gormPlan.Notes)
	}

	elasticPlan := AnalyzeSpec(core.ElasticSearch, richSpec)
	wantES := wantBase | PlanUsesElasticScriptedMetric | PlanNeedsClientPostProcessing | PlanNeedsFullClientPostProcessing
	if elasticPlan.Flags != wantES {
		t.Fatalf("unexpected elastic plan: %+v", elasticPlan)
	}
	if len(elasticPlan.Notes) < 2 {
		t.Fatalf("expected scripted_metric + calendar notes on elastic plan, got %+v", elasticPlan.Notes)
	}

	mongoPlan := AnalyzeSpec(core.MongoDB, richSpec)
	if !mongoPlan.Has(PlanUsesMongoDistinctSet) {
		t.Fatalf("mongo distinct should set PlanUsesMongoDistinctSet: %+v", mongoPlan)
	}

	esCountDistinct := AnalyzeSpec(core.ElasticSearch, Spec{
		Metrics: []Metric{{Func: Count, Field: "customer_id", Alias: "buyers", Distinct: true}},
	})
	if !esCountDistinct.Has(PlanUsesApproximateDistinct) || len(esCountDistinct.Notes) == 0 {
		t.Fatalf("ES CountDistinct should be marked approximate with note: %+v", esCountDistinct)
	}

	gormUnary := AnalyzeSpec(core.Gorm, Spec{
		Metrics: []Metric{
			{Func: Count, Alias: "plain"},
			{Func: Count, Alias: "eq_cnt", Condition: &Condition{Field: "status", Op: Eq, Value: "paid"}},
			{Func: Count, Alias: "exists_cnt", Condition: &Condition{Field: "note", Op: Exists}},
		},
	})
	if len(gormUnary.Notes) != 1 || !strings.Contains(gormUnary.Notes[0], "IS NOT NULL") {
		t.Fatalf("expected GORM unary null note, got %+v", gormUnary.Notes)
	}

	// ES 仅按分组前缀排序且无 HAVING，不应触发客户端后处理
	esGroupOrder := AnalyzeSpec(core.ElasticSearch, Spec{
		Groups:  []Group{{Field: "region", Alias: "region"}},
		Metrics: []Metric{{Func: Count, Alias: "total"}},
		Orders:  []Order{{Alias: "region", Descending: true}},
	})
	if esGroupOrder.Has(PlanNeedsClientPostProcessing) || esGroupOrder.Has(PlanNeedsFullClientPostProcessing) {
		t.Fatalf("group-prefix order without having should not need post-processing: %+v", esGroupOrder)
	}
}

func TestNormalizeSpec(t *testing.T) {
	t.Parallel()

	grouped := normalizeSpec(Spec{
		Groups:  []Group{{Field: "region", Alias: "Region"}, {Field: "channel", Alias: "Channel"}},
		Metrics: []Metric{{Func: Count, Alias: "TotalCount"}},
		Orders:  []Order{{Alias: "totalcount", Descending: true}, {Alias: "REGION", Descending: true}},
		Havings: []Having{{Alias: "TOTALCOUNT", Op: Gte, Value: 2}},
	})
	qbtest.AssertNoError(t, validateSpec(grouped))
	if grouped.Limit != defaultLimit {
		t.Fatalf("expected default limit %d, got %d", defaultLimit, grouped.Limit)
	}
	wantOrders := []Order{{Alias: "TotalCount", Descending: true}, {Alias: "Region", Descending: true}}
	if !reflect.DeepEqual(grouped.Orders, wantOrders) {
		t.Fatalf("canonical orders = %#v, want %#v", grouped.Orders, wantOrders)
	}
	wantHavings := []Having{{Alias: "TotalCount", Op: Gte, Value: 2}}
	if !reflect.DeepEqual(grouped.Havings, wantHavings) {
		t.Fatalf("canonical havings = %#v, want %#v", grouped.Havings, wantHavings)
	}

	scalar := normalizeSpec(Spec{
		Metrics: []Metric{{Func: Count, Alias: "total"}},
		Start:   10,
		Limit:   25,
	})
	if scalar.Start != 0 || scalar.Limit != 0 {
		t.Fatalf("expected scalar start=0 limit=0, got %+v", scalar)
	}
}

func TestValidateSpec(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		spec Spec
		err  error
	}{
		{
			name: "valid_grouped_and_all_metric_types",
			spec: Spec{
				Groups: []Group{{Field: "customer.region", Alias: "region"}},
				Metrics: []Metric{
					{Func: Count, Alias: "order_count"},
					{Func: Count, Field: "customer.id", Alias: "customer_count", Distinct: true},
					{Func: Sum, Field: "amount", Alias: "amount_sum"},
					{Func: Sum, Field: "amount", Alias: "unique_amount_sum", Distinct: true},
					{Func: Avg, Field: "amount", Alias: "amount_avg"},
					{Func: Min, Field: "amount", Alias: "amount_min"},
					{Func: Max, Field: "amount", Alias: "amount_max"},
				},
				Limit: 50,
			},
		},
		{
			name: "valid_rich_conditions_and_date_group",
			spec: Spec{
				Groups: []Group{{Field: "created_at", Alias: "created_day", Interval: TimeIntervalDay, TimeZone: "Asia/Shanghai"}},
				Metrics: []Metric{
					{Func: Count, Alias: "paid_total", Condition: conditionPtr(conditionFromExpression("status IN ?", []string{"paid", "settled"}))},
					{Func: Count, Alias: "arr_in", Condition: &Condition{Field: "flag", Op: NotIn, Value: [2]bool{true, false}}},
					{Func: Sum, Field: "amount", Alias: "mid_amount", Condition: conditionPtr(conditionFromExpression("amount BETWEEN ? AND ?", Range{Start: 10, End: 20}))},
					{Func: Count, Alias: "slice_between", Condition: &Condition{Field: "created_at", Op: Between, Value: []time.Time{now, now.Add(time.Hour)}}},
					{Func: Count, Alias: "like_total", Condition: &Condition{Field: "name", Op: Like, Value: "A%"}},
					{Func: Count, Alias: "deleted_total", Condition: conditionPtr(conditionFromExpression("deleted_at IS NULL", nil))},
				},
				Orders:  []Order{{Alias: "mid_amount", Descending: true}},
				Havings: []Having{havingFromExpression("mid_amount > ?", 10)},
			},
		},
		{name: "missing_metrics", spec: Spec{}, err: ErrInvalidSpec},
		{
			name: "unsafe_group_field",
			spec: Spec{
				Groups:  []Group{{Field: "region; DROP TABLE orders", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "invalid_group_alias",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "bad-alias"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "duplicate_alias_ignores_case",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "Total"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "reserved_alias",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "_id"}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "unsupported_time_interval",
			spec: Spec{
				Groups:  []Group{{Field: "created_at", Alias: "bucket", Interval: TimeInterval("decade")}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "timezone_without_interval",
			spec: Spec{
				Groups:  []Group{{Field: "created_at", Alias: "created_day", TimeZone: "Asia/Shanghai"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "invalid_timezone_characters",
			spec: Spec{
				Groups:  []Group{{Field: "created_at", Alias: "created_day", Interval: TimeIntervalDay, TimeZone: "UTC; DROP"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "count_rejects_field",
			spec: Spec{Metrics: []Metric{{Func: Count, Field: "id", Alias: "total"}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "distinct_count_requires_field",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "customer_count", Distinct: true}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "distinct_count_rejects_unsafe_field",
			spec: Spec{Metrics: []Metric{{Func: Count, Field: "customer.id; DROP", Alias: "customer_count", Distinct: true}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "distinct_rejects_avg",
			spec: Spec{Metrics: []Metric{{Func: Avg, Field: "amount", Alias: "amount_avg", Distinct: true}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "metric_requires_field",
			spec: Spec{Metrics: []Metric{{Func: Avg, Alias: "average"}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "unknown_func",
			spec: Spec{Metrics: []Metric{{Func: Func(0), Field: "amount", Alias: "value"}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "limit_exceeded",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Limit:   5001,
			},
			err: ErrLimitExceeded,
		},
		{
			name: "condition_unsafe_field",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: conditionPtr(conditionFromExpression("status; DROP = ?", "paid"))}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_unsupported_operator",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "status", Op: Operator(255), Value: "paid"}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_unary_rejects_value",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "note", Op: Exists, Value: true}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_in_rejects_empty_list",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "status", Op: In, Value: []string{}}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_in_rejects_non_scalar_element",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "status", Op: In, Value: []any{struct{}{}}}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_between_rejects_bad_range",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "amount", Op: Between, Value: []int{1}}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_between_rejects_non_scalar_bound",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "amount", Op: Between, Value: Range{Start: 1, End: []int{2}}}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_like_rejects_non_string",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "name", Op: Like, Value: 123}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "condition_eq_rejects_nil_and_non_scalar",
			spec: Spec{Metrics: []Metric{{Func: Count, Alias: "c", Condition: &Condition{Field: "status", Op: Eq, Value: nil}}}},
			err:  ErrInvalidSpec,
		},
		{
			name: "order_unknown_alias",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Orders:  []Order{{Alias: "missing"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "order_invalid_alias",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Orders:  []Order{{Alias: "1bad"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "order_duplicate_alias_ignores_case",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "Region"}},
				Metrics: []Metric{{Func: Count, Alias: "Total"}},
				Orders:  []Order{{Alias: "region"}, {Alias: "REGION", Descending: true}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "having_rejects_group_alias",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "Region"}},
				Metrics: []Metric{{Func: Count, Alias: "Total"}},
				Havings: []Having{{Alias: "region", Op: Eq, Value: 1}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "having_requires_groups",
			spec: Spec{
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Havings: []Having{{Alias: "total", Op: Gte, Value: 1}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "having_requires_numeric_value",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Havings: []Having{{Alias: "total", Op: Gte, Value: "10"}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "having_rejects_non_comparison_op",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Havings: []Having{{Alias: "total", Op: In, Value: 1}},
			},
			err: ErrInvalidSpec,
		},
		{
			name: "having_rejects_unsupported_expression",
			spec: Spec{
				Groups:  []Group{{Field: "region", Alias: "region"}},
				Metrics: []Metric{{Func: Count, Alias: "total"}},
				Havings: []Having{havingFromExpression("total like ?", 1)},
			},
			err: ErrInvalidSpec,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateSpec(normalizeSpec(tc.spec))
			if tc.err == nil {
				qbtest.AssertNoError(t, err)
				return
			}
			qbtest.AssertErrorIs(t, err, tc.err)
		})
	}

	t.Run("errors_joined_collects_all_violations", func(t *testing.T) {
		t.Parallel()
		err := validateSpec(Spec{
			Groups: []Group{{Field: "bad field", Alias: "1bad"}},
			Limit:  maxLimit + 1,
		})
		qbtest.AssertErrorIs(t, err, ErrInvalidSpec)
		qbtest.AssertErrorIs(t, err, ErrLimitExceeded)
		for _, want := range []string{"at least one metric", "group 0 field", "group 0 alias"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("expected joined error to mention %q, got %v", want, err)
			}
		}
	})
}

func TestEffectiveOrders(t *testing.T) {
	t.Parallel()

	spec := Spec{
		Groups: []Group{
			{Field: "region", Alias: "Region", Descending: true},
			{Field: "channel", Alias: "Channel"},
		},
		Orders: []Order{
			{Alias: "total", Descending: true},
			{Alias: "channel", Descending: true},
		},
	}
	got := effectiveOrders(spec)
	want := []Order{
		{Alias: "total", Descending: true},
		{Alias: "channel", Descending: true},
		{Alias: "Region", Descending: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("effectiveOrders() = %#v, want %#v", got, want)
	}
	if len(spec.Orders) != 2 {
		t.Fatalf("effectiveOrders mutated spec.Orders: %#v", spec.Orders)
	}

	spec.Orders = nil
	wantDefault := []Order{
		{Alias: "Region", Descending: true},
		{Alias: "Channel"},
	}
	if gotDefault := effectiveOrders(spec); !reflect.DeepEqual(gotDefault, wantDefault) {
		t.Fatalf("default effectiveOrders() = %#v, want %#v", gotDefault, wantDefault)
	}
}

func TestNewResultRow(t *testing.T) {
	t.Parallel()

	type namedMap map[string]any
	if row := newResultRow[map[string]any](); *row == nil {
		t.Fatal("expected initialized map[string]any row")
	}
	if row := newResultRow[namedMap](); *row == nil {
		t.Fatal("expected initialized named map row")
	}
	type summary struct{ Total int64 }
	if row := newResultRow[summary](); row == nil || row.Total != 0 {
		t.Fatalf("expected zero struct row, got %#v", row)
	}
}

func TestExpressionParsing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		query string
		value any
		want  Condition
	}{
		{"eq", "status = ?", "paid", Condition{Field: "status", Op: Eq, Value: "paid"}},
		{"double_eq", "status == ?", "paid", Condition{Field: "status", Op: Eq, Value: "paid"}},
		{"ne_bang", "status != ?", "refunded", Condition{Field: "status", Op: Ne, Value: "refunded"}},
		{"ne_sql", "status <> ?", "refunded", Condition{Field: "status", Op: Ne, Value: "refunded"}},
		{"gt", "amount > ?", 10, Condition{Field: "amount", Op: Gt, Value: 10}},
		{"gte", "amount >= ?", 10, Condition{Field: "amount", Op: Gte, Value: 10}},
		{"lt", "customer.score < ?", 100, Condition{Field: "customer.score", Op: Lt, Value: 100}},
		{"lte", "customer.score <= ?", 100, Condition{Field: "customer.score", Op: Lte, Value: 100}},
		{"in", "status IN ?", []string{"paid", "settled"}, Condition{Field: "status", Op: In, Value: []string{"paid", "settled"}}},
		{"not_in_spaces", "status not   in ?", []string{"refunded"}, Condition{Field: "status", Op: NotIn, Value: []string{"refunded"}}},
		{"between", "amount BETWEEN ? AND ?", Range{Start: 10, End: 20}, Condition{Field: "amount", Op: Between, Value: Range{Start: 10, End: 20}}},
		{"like", "customer.name LIKE ?", "A%", Condition{Field: "customer.name", Op: Like, Value: "A%"}},
		{"not_like_spaces", "customer.name not  like ?", "%test%", Condition{Field: "customer.name", Op: NotLike, Value: "%test%"}},
		{"exists", "paid_at EXISTS", nil, Condition{Field: "paid_at", Op: Exists}},
		{"not_exists", "paid_at not   exists", nil, Condition{Field: "paid_at", Op: NotExists}},
		{"is_null", "deleted_at IS NULL", nil, Condition{Field: "deleted_at", Op: IsNull}},
		{"is_not_null", "deleted_at is  not  null", nil, Condition{Field: "deleted_at", Op: IsNotNull}},
		{"unsupported", "status contains ?", "x", Condition{Field: "status contains ?", Value: "x"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := conditionFromExpression(tc.query, tc.value); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("conditionFromExpression(%q) = %#v, want %#v", tc.query, got, tc.want)
			}
		})
	}

	if got := havingFromExpression("paid_amount >= ?", 100); !reflect.DeepEqual(got, Having{Alias: "paid_amount", Op: Gte, Value: 100}) {
		t.Fatalf("havingFromExpression valid = %#v", got)
	}
	if _, ok := parseComparisonOperator("CONTAINS"); ok {
		t.Fatal("expected unknown operator token to fail parsing")
	}
}

func TestConditionRangeAndListValues(t *testing.T) {
	t.Parallel()

	if _, ok := conditionListValues(nil); ok {
		t.Fatal("nil must not be accepted as list")
	}
	if _, ok := conditionListValues(42); ok {
		t.Fatal("scalar int must not be accepted as list")
	}
	vals, ok := conditionListValues([2]string{"a", "b"})
	if !ok || !reflect.DeepEqual(vals, []any{"a", "b"}) {
		t.Fatalf("conditionListValues array = (%#v, %v)", vals, ok)
	}

	if s, e, ok := conditionRangeValues(Range{Start: 1, End: 2}); !ok || s != 1 || e != 2 {
		t.Fatalf("Range value failed: %v %v %v", s, e, ok)
	}
	if s, e, ok := conditionRangeValues(&Range{Start: 3, End: 4}); !ok || s != 3 || e != 4 {
		t.Fatalf("*Range value failed: %v %v %v", s, e, ok)
	}
	if _, _, ok := conditionRangeValues((*Range)(nil)); ok {
		t.Fatal("nil *Range must return ok=false")
	}
	if s, e, ok := conditionRangeValues([]int{5, 6}); !ok || s != 5 || e != 6 {
		t.Fatalf("2-element slice range failed: %v %v %v", s, e, ok)
	}
	if _, _, ok := conditionRangeValues([]int{5}); ok {
		t.Fatal("1-element slice must return ok=false")
	}
	if _, _, ok := conditionRangeValues("not-a-range"); ok {
		t.Fatal("string must return ok=false")
	}
}

func TestSQLLikePatternConversions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		pattern      string
		wantRegexp   string
		wantWildcard string
	}{
		{`A%_z`, `^A.*.z$`, `A*?z`},
		{`100\%\_\\`, `^100%_\\$`, `100%_\\`},
		{`a.b+c(d)[e]*?`, `^a\.b\+c\(d\)\[e\]\*\?$`, `a.b+c(d)[e]\*\?`},
		{`trail\`, `^trail\\$`, `trail\\`},
	}

	for _, tc := range cases {
		if got := sqlLikePatternToRegexp(tc.pattern); got != tc.wantRegexp {
			t.Errorf("sqlLikePatternToRegexp(%q) = %q, want %q", tc.pattern, got, tc.wantRegexp)
		}
		if got := sqlLikePatternToWildcard(tc.pattern); got != tc.wantWildcard {
			t.Errorf("sqlLikePatternToWildcard(%q) = %q, want %q", tc.pattern, got, tc.wantWildcard)
		}
	}
}
