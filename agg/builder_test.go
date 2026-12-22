package agg

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type pipelineRow struct {
	Total int64 `bson:"total" json:"total"`
}

type minimalQuerier struct{}

func (minimalQuerier) Query(context.Context) (*Result[pipelineRow], error) { return nil, nil }
func (minimalQuerier) Explain(context.Context) (string, error)             { return "", nil }
func (minimalQuerier) Meta() Meta                                          { return Meta{} }

var (
	_ Querier[pipelineRow]             = minimalQuerier{}
	_ SpecConfigurer[pipelineRow]      = (*MongoBuilder[pipelineRow])(nil)
	_ SpecChainConfigurer[pipelineRow] = (*MongoBuilder[pipelineRow])(nil)
	_ Builder[pipelineRow]             = (*MongoBuilder[pipelineRow])(nil)
)

type testCtxKey string

func TestBuilder_PipelineOrderAndHooks(t *testing.T) {
	t.Parallel()

	t.Run("before_middlewares_handler_after_and_ctx_propagation", func(t *testing.T) {
		t.Parallel()
		data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{}))
		builder := NewMongoBuilder[pipelineRow](data)
		builder.SetSpec(Spec{Metrics: []Metric{{Func: Count, Alias: "total"}}})

		events := make([]string, 0, 8)
		var afterResult *Result[pipelineRow]
		var afterErr error
		var afterCtxVal any

		builder.SetBeforeHook(func(ctx context.Context) context.Context {
			events = append(events, "before")
			return context.WithValue(ctx, testCtxKey("trace"), "trace-1")
		})
		builder.Use(nil) // nil middleware 应被安全忽略
		builder.Use(func(ctx context.Context, q Querier[pipelineRow], next Handler[pipelineRow]) (*Result[pipelineRow], error) {
			if ctx.Value(testCtxKey("trace")) != "trace-1" || q != builder {
				t.Errorf("mw1 received unexpected ctx=%v querier=%v", ctx.Value(testCtxKey("trace")), q)
			}
			events = append(events, "mw1-before")
			result, err := next(ctx)
			events = append(events, "mw1-after")
			return result, err
		})
		builder.Use(func(ctx context.Context, _ Querier[pipelineRow], next Handler[pipelineRow]) (*Result[pipelineRow], error) {
			events = append(events, "mw2-before")
			result, err := next(ctx)
			events = append(events, "mw2-after")
			return result, err
		})
		builder.Use(func(context.Context, Querier[pipelineRow], Handler[pipelineRow]) (*Result[pipelineRow], error) {
			events = append(events, "short-circuit")
			return &Result[pipelineRow]{Rows: []*pipelineRow{{Total: 3}}, Total: 1}, nil
		})
		builder.SetAfterHook(func(ctx context.Context, res *Result[pipelineRow], err error) {
			events = append(events, "after")
			afterCtxVal = ctx.Value(testCtxKey("trace"))
			afterResult = res
			afterErr = err
		})

		result, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if len(result.Rows) != 1 || result.Rows[0].Total != 3 || result.Total != 1 {
			t.Fatalf("unexpected result: %+v", result)
		}
		qbtest.AssertStringSliceEqual(t, events, []string{
			"before", "mw1-before", "mw2-before", "short-circuit", "mw2-after", "mw1-after", "after",
		})
		if afterCtxVal != "trace-1" || afterResult != result || afterErr != nil {
			t.Fatalf("unexpected after hook args: ctx=%v res=%v err=%v", afterCtxVal, afterResult, afterErr)
		}
		if builder.Meta().StartTime.IsZero() {
			t.Fatal("expected StartTime to be recorded on Meta")
		}
	})

	t.Run("after_hook_receives_handler_error", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("middleware boom")
		data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{}))
		builder := NewMongoBuilder[pipelineRow](data)
		builder.Count("total")

		var gotErr error
		builder.Use(func(context.Context, Querier[pipelineRow], Handler[pipelineRow]) (*Result[pipelineRow], error) {
			return nil, sentinel
		})
		builder.SetAfterHook(func(_ context.Context, _ *Result[pipelineRow], err error) {
			gotErr = err
		})

		_, err := builder.Query(t.Context())
		qbtest.AssertErrorIs(t, err, sentinel)
		qbtest.AssertErrorIs(t, gotErr, sentinel)
	})

	t.Run("prepare_errors_skip_hooks_and_middlewares", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			data    *core.DBProxy
			setup   func(*MongoBuilder[pipelineRow])
			wantErr error
		}{
			{
				name:    "nil_proxy",
				data:    nil,
				setup:   func(b *MongoBuilder[pipelineRow]) { b.Count("total") },
				wantErr: core.ErrDataNotConfigured,
			},
			{
				name:    "missing_adapter",
				data:    core.NewDBProxyWithAdapters(),
				setup:   func(b *MongoBuilder[pipelineRow]) { b.Count("total") },
				wantErr: core.ErrDataNotConfigured,
			},
			{
				name:    "invalid_spec",
				data:    core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{})),
				setup:   func(*MongoBuilder[pipelineRow]) {},
				wantErr: ErrInvalidSpec,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				called := false
				builder := NewMongoBuilder[pipelineRow](tc.data)
				tc.setup(builder)
				builder.SetBeforeHook(func(ctx context.Context) context.Context {
					called = true
					return ctx
				})
				builder.Use(func(ctx context.Context, _ Querier[pipelineRow], next Handler[pipelineRow]) (*Result[pipelineRow], error) {
					called = true
					return next(ctx)
				})
				builder.SetAfterHook(func(context.Context, *Result[pipelineRow], error) {
					called = true
				})

				_, err := builder.Query(t.Context())
				qbtest.AssertErrorIs(t, err, tc.wantErr)
				if called {
					t.Fatal("hooks/middlewares must not run when prepare fails")
				}
			})
		}
	})
}

func TestBuilder_SpecChainAndSetters(t *testing.T) {
	t.Parallel()

	t.Run("basic_and_advanced_chain_methods", func(t *testing.T) {
		t.Parallel()
		paid := conditionFromExpression("status = ?", "paid")
		builder := NewMongoBuilder[pipelineRow](nil)
		builder.GroupBy("region", "region").
			GroupByDesc("customer.tier", "tier").
			GroupByDate("created_at", "day", TimeIntervalDay).
			GroupByDateWithTimeZone("updated_at", "hour", TimeIntervalHour, "Asia/Shanghai").
			AddGroup(Group{Field: "channel", Alias: "channel"}).
			Count("order_count").
			CountIf("paid_count", "status = ?", "paid").
			CountDistinct("customer.id", "customer_count").
			CountDistinctIf("customer.id", "paid_customers", "status = ?", "paid").
			Sum("amount", "amount_sum").
			SumIf("amount", "paid_sum", "status = ?", "paid").
			SumDistinct("amount", "unique_amount_sum").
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
			AddOrder(Order{Alias: "order_count", Descending: true}).
			Having("paid_sum >= ?", 100.5).
			AddHaving(Having{Alias: "order_count", Op: Gt, Value: 1}).
			SetStart(5).
			SetLimit(25)

		got := builder.Meta().Spec
		qbtest.AssertNoError(t, validateSpec(normalizeSpec(got)))
		if len(got.Groups) != 5 || len(got.Metrics) != 18 || len(got.Orders) != 3 || len(got.Havings) != 2 || got.Start != 5 || got.Limit != 25 {
			t.Fatalf("unexpected spec counts: groups=%d metrics=%d orders=%d havings=%d start=%d limit=%d",
				len(got.Groups), len(got.Metrics), len(got.Orders), len(got.Havings), got.Start, got.Limit)
		}

		// 真正传入 builder 的 paid 条件修改后，不应影响已存储的 Spec
		paid.Value = "refunded"
		whereMetric := builder.Meta().Spec.Metrics[16]
		if whereMetric.Alias != "paid_fee" || whereMetric.Condition == nil || whereMetric.Condition.Value != "paid" {
			t.Fatalf("MetricWhere did not defensively copy condition: %#v", whereMetric)
		}
	})

	t.Run("replace_setters_and_configure_spec", func(t *testing.T) {
		t.Parallel()
		builder := NewMongoBuilder[pipelineRow](nil)
		builder.Count("old_total")
		// 空 ConfigureSpec 不应改动状态
		builder.ConfigureSpec()
		if len(builder.Meta().Spec.Metrics) != 1 {
			t.Fatalf("empty ConfigureSpec altered metrics: %#v", builder.Meta().Spec.Metrics)
		}

		builder.SetSpec(Spec{}).
			SetGroups(Group{Field: "region", Alias: "region", Descending: true}).
			SetMetrics(Metric{Func: Count, Alias: "total"}).
			SetOrders(Order{Alias: "total", Descending: true}).
			SetHavings(Having{Alias: "total", Op: Gte, Value: 2}).
			SetLimit(10)

		want := Spec{
			Groups:  []Group{{Field: "region", Alias: "region", Descending: true}},
			Metrics: []Metric{{Func: Count, Alias: "total"}},
			Orders:  []Order{{Alias: "total", Descending: true}},
			Havings: []Having{{Alias: "total", Op: Gte, Value: 2}},
			Limit:   10,
		}
		if got := builder.Meta().Spec; !reflect.DeepEqual(got, want) {
			t.Fatalf("got spec %#v, want %#v", got, want)
		}

		builder.ConfigureSpec(nil, func(spec *SpecBuilder) {
			spec.SetLimit(30)
		})
		if got := builder.Meta().Spec.Limit; got != 30 {
			t.Fatalf("expected limit 30 after ConfigureSpec, got %d", got)
		}
	})
}

func TestBuilder_MetaAndDefensiveCopy(t *testing.T) {
	t.Parallel()

	statuses := []string{"paid", "settled"}
	window := &Range{Start: 10, End: 20}
	initial := Spec{
		Groups:  make([]Group, 1, 2),
		Metrics: make([]Metric, 2, 3),
		Orders:  []Order{{Alias: "region"}},
		Havings: []Having{{Alias: "paid_total", Op: Gte, Value: 1}},
	}
	initial.Groups[0] = Group{Field: "region", Alias: "region"}
	initial.Metrics[0] = Metric{Func: Count, Alias: "paid_total", Condition: &Condition{Field: "status", Op: In, Value: statuses}}
	initial.Metrics[1] = Metric{Func: Sum, Field: "amount", Alias: "mid_amount", Condition: &Condition{Field: "amount", Op: Between, Value: window}}

	builder := NewMongoBuilder[pipelineRow](nil)
	builder.SetSpec(initial).
		GroupBy("tier", "tier").
		SetStart(20).
		SetLimit(10).
		SetNeedTotal(false).
		SetTotalLimit(1000)

	// 验证对 builder 的追加没有覆盖 initial 底层数组中的多余容量槽位
	if initial.Groups[:2][1] != (Group{}) {
		t.Fatalf("builder append corrupted initial Groups backing array: %#v", initial.Groups[:2])
	}
	// 原地修改 initial / statuses / window，不应污染 builder
	initial.Groups[0].Alias = "mutated_initial"
	statuses[0] = "refunded"
	window.Start = 99

	meta := builder.Meta()
	if meta.QueryMode() != "aggregate" || meta.DataSource != core.MongoDB || meta.Start != 20 || meta.Spec.Limit != 10 || meta.NeedTotal || meta.TotalLimit != 1000 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if meta.Spec.Groups[0].Alias != "region" {
		t.Fatalf("builder shared Groups with initial: %#v", meta.Spec.Groups)
	}
	gotStatuses, ok := meta.Spec.Metrics[0].Condition.Value.([]string)
	if !ok || gotStatuses[0] != "paid" {
		t.Fatalf("builder shared condition slice with caller: %#v", meta.Spec.Metrics[0].Condition.Value)
	}
	gotWindow, ok := meta.Spec.Metrics[1].Condition.Value.(*Range)
	if !ok || gotWindow.Start != 10 || gotWindow.End != 20 {
		t.Fatalf("builder shared *Range with caller: %#v", meta.Spec.Metrics[1].Condition.Value)
	}

	// 修改 Meta() 返回的引用字段，不应反向污染 builder
	meta.Spec.Groups[0].Alias = "mutated_meta"
	meta.Spec.Orders[0].Alias = "mutated_order"
	meta.Spec.Havings[0].Alias = "mutated_having"
	gotStatuses[0] = "mutated_status"
	gotWindow.Start = 77

	fresh := builder.Meta().Spec
	if fresh.Groups[0].Alias != "region" ||
		fresh.Orders[0].Alias != "region" ||
		fresh.Havings[0].Alias != "paid_total" ||
		fresh.Metrics[0].Condition.Value.([]string)[0] != "paid" ||
		fresh.Metrics[1].Condition.Value.(*Range).Start != 10 {
		t.Fatalf("Meta() leaked mutable references into builder: %#v", fresh)
	}
}

func TestBuilder_CloneBaseIsolation(t *testing.T) {
	t.Parallel()

	data := core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{}))
	original := NewMongoBuilder[pipelineRow](data)
	original.GroupBy("region", "region").
		Count("total").
		SetStart(20).
		SetLimit(10).
		SetNeedTotal(false).
		SetTotalLimit(1000)

	// 预填 3 个中间件使 len=3, cap=4，确保验证中间件底层数组隔离
	pass := func(ctx context.Context, _ Querier[pipelineRow], next Handler[pipelineRow]) (*Result[pipelineRow], error) {
		return next(ctx)
	}
	original.Use(pass).Use(pass).Use(pass)

	cloned := original.Clone()
	cloned.GroupByDesc("channel", "channel").
		SetStart(30).
		SetLimit(5).
		SetNeedTotal(true).
		SetTotalLimit(2000)

	// 分别向 original 与 cloned 追加第 4 个不同中间件，验证互不覆写底层数组
	var origSeen, cloneSeen string
	original.Use(func(context.Context, Querier[pipelineRow], Handler[pipelineRow]) (*Result[pipelineRow], error) {
		origSeen = "orig"
		return &Result[pipelineRow]{}, nil
	})
	cloned.Use(func(context.Context, Querier[pipelineRow], Handler[pipelineRow]) (*Result[pipelineRow], error) {
		cloneSeen = "clone"
		return &Result[pipelineRow]{}, nil
	})

	_, err := original.Query(t.Context())
	qbtest.AssertNoError(t, err)
	_, err = cloned.Query(t.Context())
	qbtest.AssertNoError(t, err)
	if origSeen != "orig" || cloneSeen != "clone" {
		t.Fatalf("middlewares backing array shared between original and clone: orig=%q clone=%q", origSeen, cloneSeen)
	}

	origMeta := original.Meta()
	if len(origMeta.Spec.Groups) != 1 || origMeta.Start != 20 || origMeta.Spec.Limit != 10 || origMeta.NeedTotal || origMeta.TotalLimit != 1000 {
		t.Fatalf("clone mutation leaked to original: %+v", origMeta)
	}

	cloneMeta := cloned.Meta()
	if len(cloneMeta.Spec.Groups) != 2 || cloneMeta.Start != 30 || cloneMeta.Spec.Limit != 5 || !cloneMeta.NeedTotal || cloneMeta.TotalLimit != 2000 {
		t.Fatalf("clone meta unexpected: %+v", cloneMeta)
	}
	// 修改 cloneMeta.Spec 应不污染 cloned 自身
	cloneMeta.Spec.Groups[0].Alias = "changed"
	if cloned.Meta().Spec.Groups[0].Alias != "region" {
		t.Fatalf("cloned.Meta() leaked mutable Groups slice: %#v", cloned.Meta().Spec.Groups)
	}
}
