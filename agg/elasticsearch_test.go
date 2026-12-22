package agg

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
)

type elasticSummary struct {
	Region          string   `json:"region"`
	Total           int64    `json:"total"`
	BuyerCount      int64    `json:"buyer_count"`
	UniqueAmountSum *float64 `json:"unique_amount_sum"`
	Amount          *float64 `json:"amount_sum"`
	AvgAmount       *float64 `json:"amount_avg"`
	MinAmount       *float64 `json:"amount_min"`
	MaxAmount       *float64 `json:"amount_max"`
}

type elasticAdvancedSummary struct {
	Region     string   `json:"region"`
	Total      int64    `json:"total"`
	PaidTotal  int64    `json:"paid_total"`
	PaidAmount *float64 `json:"paid_amount"`
}

func newStubESData() *core.DBProxy {
	return core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(&elastic.Client{}))
}

func decodeESJSON(t testing.TB, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	qbtest.AssertNoError(t, json.Unmarshal([]byte(raw), &m))
	return m
}

func TestElasticSearchBuilder_Clone(t *testing.T) {
	t.Parallel()

	base := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
	base.SetFilter(elastic.NewTermQuery("status", "paid"))
	base.GroupBy("region.keyword", "region").Count("total").SetLimit(10).SetTotalLimit(50)

	cloned := base.Clone()
	cloned.SetFilter(elastic.NewTermQuery("status", "refunded"))
	cloned.GroupBy("channel.keyword", "channel").SetLimit(5).SetNeedTotal(false).SetTotalLimit(20)

	baseExplain, err := base.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	if !strings.Contains(baseExplain, `"paid"`) || strings.Contains(baseExplain, `"refunded"`) || strings.Contains(baseExplain, `"channel.keyword"`) {
		t.Fatalf("clone mutation leaked into base: %s", baseExplain)
	}
	if base.Meta().Spec.Limit != 10 || base.Meta().TotalLimit != 50 || !base.Meta().NeedTotal {
		t.Fatalf("base meta mutated: %+v", base.Meta())
	}

	clonedExplain, err := cloned.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	if !strings.Contains(clonedExplain, `"refunded"`) || !strings.Contains(clonedExplain, `"channel.keyword"`) {
		t.Fatalf("cloned explain missing own state: %s", clonedExplain)
	}

	var seen Querier[elasticSummary]
	cloned.Use(func(_ context.Context, q Querier[elasticSummary], _ Handler[elasticSummary]) (*Result[elasticSummary], error) {
		seen = q
		return &Result[elasticSummary]{}, nil
	})
	_, err = cloned.Query(t.Context())
	qbtest.AssertNoError(t, err)
	if seen != cloned {
		t.Fatalf("expected cloned builder in middleware, got %v", seen)
	}
}

func TestElasticSearchBuilder_Explain(t *testing.T) {
	t.Parallel()

	t.Run("grouped_metrics_and_sum_distinct_string_keys", func(t *testing.T) {
		t.Parallel()
		builder := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		builder.SetFilter(elastic.NewTermQuery("status", "paid"))
		builder.GroupByDesc("region.keyword", "region").
			Count("total").
			CountDistinct("customer.id", "buyer_count").
			Sum("amount", "amount_sum").
			SumDistinct("amount", "unique_amount_sum").
			Avg("amount", "amount_avg").
			Min("amount", "amount_min").
			Max("amount", "amount_max").
			SetLimit(30)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		payload := decodeESJSON(t, explanation)
		if payload["index"] != "orders" || payload["size"] != float64(0) {
			t.Fatalf("unexpected header: index=%v size=%v", payload["index"], payload["size"])
		}
		for _, fragment := range []string{
			`"composite"`, `"region.keyword"`, `"order": "desc"`, `"size": 30`,
			`"cardinality"`, `"customer.id"`, `"sum"`, `"avg"`, `"min"`, `"max"`, `"scripted_metric"`,
			`for (def item : doc[params.field])`, `doubleValue() + 0.0d`,
			`state.values.put(Double.toString(value), value)`, `values.putAll(state)`, `values.values()`,
		} {
			if !strings.Contains(explanation, fragment) {
				t.Fatalf("expected explanation to contain %q:\n%s", fragment, explanation)
			}
		}
		if strings.Contains(explanation, "state.values[value]") {
			t.Fatalf("SumDistinct script must not use numeric map keys:\n%s", explanation)
		}
	})

	t.Run("scalar_uses_match_all_without_composite", func(t *testing.T) {
		t.Parallel()
		builder := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		builder.Count("total").Sum("amount", "amount_sum")

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		payload := decodeESJSON(t, explanation)
		if _, hasPost := payload["client_post_processing"]; hasPost {
			t.Fatalf("scalar query must not carry client_post_processing: %s", explanation)
		}
		if strings.Contains(explanation, elasticBucketAggregation) || !strings.Contains(explanation, `"match_all"`) {
			t.Fatalf("unexpected scalar explain:\n%s", explanation)
		}
	})

	t.Run("client_post_processing_modes", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name               string
			build              func(*ElasticSearchBuilder[elasticAdvancedSummary])
			wantHasPost        bool
			wantFullScan       bool
			wantHavings        bool
			wantOrders         bool
			wantTotal          bool
			wantBucketSelector bool
			wantCompositeSize  float64
		}{
			{
				name: "metric_order_and_having_full_scan",
				build: func(b *ElasticSearchBuilder[elasticAdvancedSummary]) {
					b.GroupBy("region.keyword", "region").
						Count("total").
						CountIf("paid_total", "status = ?", "paid").
						SumIf("amount", "paid_amount", "status = ?", "paid").
						Having("paid_amount >= ?", 100).
						OrderByDesc("paid_amount").
						SetLimit(5)
				},
				wantHasPost:        true,
				wantFullScan:       true,
				wantHavings:        true,
				wantOrders:         true,
				wantTotal:          true,
				wantBucketSelector: true,
				wantCompositeSize:  elasticCompositePageSize,
			},
			{
				name: "group_prefix_order_no_total_avoids_post_processing",
				build: func(b *ElasticSearchBuilder[elasticAdvancedSummary]) {
					b.GroupBy("region.keyword", "region").
						GroupBy("channel.keyword", "channel").
						Count("total").
						OrderByDesc("region").
						SetNeedTotal(false).
						SetLimit(5)
				},
				wantHasPost:        false,
				wantBucketSelector: false,
				wantCompositeSize:  5,
			},
			{
				name: "having_only_no_total_avoids_full_scan",
				build: func(b *ElasticSearchBuilder[elasticAdvancedSummary]) {
					b.GroupBy("region.keyword", "region").
						Count("total").
						Having("total >= ?", 2).
						SetNeedTotal(false).
						SetLimit(5)
				},
				wantHasPost:        true,
				wantFullScan:       false,
				wantHavings:        true,
				wantOrders:         false,
				wantTotal:          false,
				wantBucketSelector: true,
				wantCompositeSize:  elasticCompositePageSize,
			},
			{
				name: "exact_total_marks_full_scan",
				build: func(b *ElasticSearchBuilder[elasticAdvancedSummary]) {
					b.GroupBy("region.keyword", "region").Count("total").SetLimit(5)
				},
				wantHasPost:        true,
				wantFullScan:       true,
				wantTotal:          true,
				wantBucketSelector: false,
				wantCompositeSize:  5,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				b := NewElasticSearchBuilder[elasticAdvancedSummary](newStubESData(), "orders")
				tc.build(b)
				explanation, err := b.Explain(t.Context())
				qbtest.AssertNoError(t, err)
				if strings.Contains(explanation, `"bucket_sort"`) {
					t.Fatalf("must not emit bucket_sort:\n%s", explanation)
				}
				if gotBS := strings.Contains(explanation, `"bucket_selector"`); gotBS != tc.wantBucketSelector {
					t.Fatalf("bucket_selector=%v, want %v:\n%s", gotBS, tc.wantBucketSelector, explanation)
				}

				payload := decodeESJSON(t, explanation)
				postRaw, hasPost := payload["client_post_processing"]
				if hasPost != tc.wantHasPost {
					t.Fatalf("has client_post_processing=%v, want %v", hasPost, tc.wantHasPost)
				}
				if hasPost {
					post := postRaw.(map[string]any)
					if post["full_scan"] != tc.wantFullScan || post["havings"] != tc.wantHavings || post["orders"] != tc.wantOrders || post["total"] != tc.wantTotal {
						t.Fatalf("unexpected client_post_processing: %#v", post)
					}
				}
				root := payload["aggregations"].(map[string]any)[elasticRootAggregation].(map[string]any)
				comp := root["aggregations"].(map[string]any)[elasticBucketAggregation].(map[string]any)["composite"].(map[string]any)
				if comp["size"] != tc.wantCompositeSize {
					t.Fatalf("composite size=%v, want %v", comp["size"], tc.wantCompositeSize)
				}
			})
		}
	})

	t.Run("having_on_sum_distinct_skips_bucket_selector", func(t *testing.T) {
		t.Parallel()
		onlyDistinct := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		onlyDistinct.GroupBy("region.keyword", "region").
			SumDistinct("amount", "unique_amount_sum").
			Having("unique_amount_sum >= ?", 30).
			SetNeedTotal(false)

		if onlyDistinct.shouldAttachHavingPipeline() || !onlyDistinct.needsElasticClientPostProcessing() {
			t.Fatal("SumDistinct HAVING must run client-side without bucket_selector")
		}
		explanation, err := onlyDistinct.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		if strings.Contains(explanation, `"bucket_selector"`) {
			t.Fatalf("SumDistinct HAVING must not emit bucket_selector:\n%s", explanation)
		}

		mixed := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		mixed.GroupBy("region.keyword", "region").
			Count("total").
			SumDistinct("amount", "unique_amount_sum").
			Having("total >= ?", 2).
			Having("unique_amount_sum >= ?", 30)
		mixedExplanation, err := mixed.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		if !strings.Contains(mixedExplanation, `"bucket_selector"`) || !strings.Contains(mixedExplanation, `"_count"`) {
			t.Fatalf("expected bucket_selector on _count:\n%s", mixedExplanation)
		}
		if strings.Contains(mixedExplanation, `"value": "unique_amount_sum"`) {
			t.Fatalf("bucket_selector must not reference scripted_metric:\n%s", mixedExplanation)
		}
	})

	t.Run("date_group_rich_conditions_and_plan_flags", func(t *testing.T) {
		t.Parallel()
		builder := NewElasticSearchBuilder[elasticAdvancedSummary](newStubESData(), "orders")
		builder.GroupByDateWithTimeZone("created_at", "created_day", TimeIntervalDay, "Asia/Shanghai").
			CountIf("paid_total", "status IN ?", []string{"paid", "settled"}).
			SumIf("amount", "mid_amount", "amount BETWEEN ? AND ?", Range{Start: 10, End: 20}).
			CountIf("named_total", "customer.name LIKE ?", "A%").
			SetLimit(5)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		for _, fragment := range []string{`"date_histogram"`, `"calendar_interval": "day"`, `"time_zone": "Asia/Shanghai"`, `"terms"`, `"range"`, `"wildcard"`} {
			if !strings.Contains(explanation, fragment) {
				t.Fatalf("expected explanation to contain %q:\n%s", fragment, explanation)
			}
		}
		payload := decodeESJSON(t, explanation)
		gotFlags := PlanFlags(payload["plan"].(map[string]any)["flags"].(float64))
		wantFlags := PlanHasConditionalMetrics | PlanHasDateGroups
		if gotFlags != wantFlags {
			t.Fatalf("plan flags=%d, want %d", gotFlags, wantFlags)
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		_, err := NewElasticSearchBuilder[elasticSummary](nil, "orders").Count("total").Explain(t.Context())
		qbtest.AssertErrorIs(t, err, core.ErrDataNotConfigured)

		_, err = NewElasticSearchBuilder[elasticSummary](newStubESData(), "").Count("total").Explain(t.Context())
		qbtest.AssertErrorIs(t, err, ErrIndexNotConfigured)

		_, err = NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders").Explain(t.Context())
		qbtest.AssertErrorIs(t, err, ErrInvalidSpec)
	})
}

func TestElasticSearchBuilder_Query(t *testing.T) {
	t.Parallel()

	t.Run("scalar_direct_path_all_metrics_and_null_handling", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{
			OnSearch: func(_ string, _ map[string]any, _ int) (int, string, bool) {
				return http.StatusOK, `{
					"aggregations": {
						"_querybuilder_aggregate": {
							"doc_count": 4,
							"buyer_count": {"value": null},
							"amount_sum": {"value": 100.5},
							"unique_amount_sum": {"value": null},
							"amount_avg": {"value": 25.125},
							"amount_min": {"value": 10.0},
							"amount_max": {"value": 50.5}
						}
					}
				}`, true
			},
		})
		builder := NewElasticSearchBuilder[elasticSummary](core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(client)), "orders")
		builder.Count("total").
			CountDistinct("customer_id", "buyer_count").
			Sum("amount", "amount_sum").
			SumDistinct("amount", "unique_amount_sum").
			Avg("amount", "amount_avg").
			Min("amount", "amount_min").
			Max("amount", "amount_max")

		res, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if stub.SearchCallCount() != 1 || res.Total != 1 || len(res.Rows) != 1 {
			t.Fatalf("unexpected scalar query result: calls=%d res=%+v", stub.SearchCallCount(), res)
		}
		row := res.Rows[0]
		if row.Total != 4 || row.BuyerCount != 0 ||
			row.UniqueAmountSum == nil || *row.UniqueAmountSum != 0 ||
			row.Amount == nil || *row.Amount != 100.5 ||
			row.AvgAmount == nil || *row.AvgAmount != 25.125 ||
			row.MinAmount == nil || *row.MinAmount != 10.0 ||
			row.MaxAmount == nil || *row.MaxAmount != 50.5 {
			t.Fatalf("unexpected scalar row: %+v", row)
		}
	})

	t.Run("simple_grouped_direct_path", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{
			OnSearch: func(_ string, _ map[string]any, _ int) (int, string, bool) {
				return http.StatusOK, `{
					"aggregations": {
						"_querybuilder_aggregate": {
							"doc_count": 3,
							"_querybuilder_groups": {
								"buckets": [{"key": {"region": "east"}, "doc_count": 3}]
							}
						}
					}
				}`, true
			},
		})
		builder := NewElasticSearchBuilder[elasticSummary](core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(client)), "orders")
		builder.GroupBy("region.keyword", "region").Count("total").SetNeedTotal(false).SetLimit(7)

		res, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if stub.SearchCallCount() != 1 || res.Total != 0 || len(res.Rows) != 1 || res.Rows[0].Region != "east" {
			t.Fatalf("unexpected simple grouped result: calls=%d res=%+v", stub.SearchCallCount(), res)
		}
	})

	t.Run("composite_continues_past_empty_filtered_page_and_sends_after_key", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{
			OnSearch: func(_ string, _ map[string]any, call int) (int, string, bool) {
				switch call {
				case 1:
					return http.StatusOK, `{
						"aggregations": {
							"_querybuilder_aggregate": {
								"doc_count": 10,
								"_querybuilder_groups": {
									"after_key": {"region": "east"},
									"buckets": []
								}
							}
						}
					}`, true
				case 2:
					return http.StatusOK, `{
						"aggregations": {
							"_querybuilder_aggregate": {
								"doc_count": 10,
								"_querybuilder_groups": {
									"buckets": [{"key": {"region": "west"}, "doc_count": 5}]
								}
							}
						}
					}`, true
				default:
					return http.StatusInternalServerError, `{"error":"unexpected extra call"}`, true
				}
			},
		})
		builder := NewElasticSearchBuilder[elasticSummary](core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(client)), "orders")
		builder.GroupBy("region.keyword", "region").Count("total").Having("total >= ?", 5).SetLimit(10)

		res, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if stub.SearchCallCount() != 2 {
			t.Fatalf("expected 2 composite search calls, got %d", stub.SearchCallCount())
		}
		if len(res.Rows) != 1 || res.Rows[0].Region != "west" || res.Rows[0].Total != 5 || res.Total != 1 {
			t.Fatalf("unexpected result: rows=%#v total=%d", res.Rows, res.Total)
		}

		// 在主 goroutine 精确校验第 2 次请求确实携带了 after: {"region": "east"}
		bodies := stub.SearchBodies()
		page2Comp := bodies[1]["aggregations"].(map[string]any)[elasticRootAggregation].(map[string]any)["aggregations"].(map[string]any)[elasticBucketAggregation].(map[string]any)["composite"].(map[string]any)
		after, ok := page2Comp["after"].(map[string]any)
		if !ok || after["region"] != "east" {
			t.Fatalf("page 2 composite request missing expected after key: %#v", page2Comp)
		}
	})

	t.Run("composite_stops_early_when_page_and_total_limit_satisfied", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{
			OnSearch: func(_ string, _ map[string]any, call int) (int, string, bool) {
				switch call {
				case 1:
					return http.StatusOK, `{
						"aggregations": {
							"_querybuilder_aggregate": {
								"doc_count": 10,
								"_querybuilder_groups": {
									"after_key": {"region": "b"},
									"buckets": [
										{"key": {"region": "a"}, "doc_count": 2},
										{"key": {"region": "b"}, "doc_count": 3}
									]
								}
							}
						}
					}`, true
				default:
					return http.StatusInternalServerError, `{"error":"should have stopped early"}`, true
				}
			},
		})
		builder := NewElasticSearchBuilder[elasticSummary](core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(client)), "orders")
		builder.GroupBy("region.keyword", "region").Count("total").SetLimit(1).SetTotalLimit(2)

		res, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if stub.SearchCallCount() != 1 || res.Total != 2 || len(res.Rows) != 1 || res.Rows[0].Region != "a" {
			t.Fatalf("expected early stop after 1 call: calls=%d total=%d rows=%#v", stub.SearchCallCount(), res.Total, res.Rows)
		}
	})

	t.Run("full_post_processing_multi_page_having_sort_offset_and_total_cap", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{
			OnSearch: func(_ string, _ map[string]any, call int) (int, string, bool) {
				switch call {
				case 1:
					return http.StatusOK, `{
						"aggregations": {
							"_querybuilder_aggregate": {
								"doc_count": 12,
								"_querybuilder_groups": {
									"after_key": {"region": "east"},
									"buckets": [
										{"key": {"region": "east"}, "doc_count": 3, "paid_amount": {"value": 90}},
										{"key": {"region": "west"}, "doc_count": 2, "paid_amount": {"value": 200}}
									]
								}
							}
						}
					}`, true
				case 2:
					return http.StatusOK, `{
						"aggregations": {
							"_querybuilder_aggregate": {
								"doc_count": 12,
								"_querybuilder_groups": {
									"buckets": [
										{"key": {"region": "north"}, "doc_count": 4, "paid_amount": {"value": 150}},
										{"key": {"region": "south"}, "doc_count": 3, "paid_amount": {"value": 120}}
									]
								}
							}
						}
					}`, true
				default:
					return http.StatusInternalServerError, `{"error":"unexpected extra call"}`, true
				}
			},
		})
		builder := NewElasticSearchBuilder[elasticAdvancedSummary](core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(client)), "orders")
		builder.GroupBy("region.keyword", "region").
			Count("total").
			Sum("amount", "paid_amount").
			Having("paid_amount >= ?", 100).
			OrderByDesc("paid_amount").
			SetStart(1).
			SetLimit(1).
			SetTotalLimit(2)

		res, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if stub.SearchCallCount() != 2 || res.Total != 2 || len(res.Rows) != 1 {
			t.Fatalf("unexpected full post-processing result: calls=%d total=%d rows=%#v", stub.SearchCallCount(), res.Total, res.Rows)
		}
		if res.Rows[0].Region != "north" || res.Rows[0].PaidAmount == nil || *res.Rows[0].PaidAmount != 150 {
			t.Fatalf("unexpected page row: %+v", res.Rows[0])
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		_, err := NewElasticSearchBuilder[elasticSummary](nil, "orders").Count("total").Query(t.Context())
		qbtest.AssertErrorIs(t, err, core.ErrDataNotConfigured)

		_, err = NewElasticSearchBuilder[elasticSummary](newStubESData(), "").Count("total").Query(t.Context())
		qbtest.AssertErrorIs(t, err, ErrIndexNotConfigured)

		_, errClient := qbtest.NewESTestStub(t, qbtest.ESStubConfig{SearchStatus: http.StatusInternalServerError})
		errData := core.NewDBProxyWithAdapters(core.NewElasticSearchAdapter(errClient))

		// 直接路径 HTTP 错误
		_, err = NewElasticSearchBuilder[elasticSummary](errData, "orders").Count("total").Query(t.Context())
		if err == nil || !strings.Contains(err.Error(), "executing elasticsearch aggregate query") {
			t.Fatalf("expected wrapped direct query error, got %v", err)
		}
		// composite 顺序分页路径 HTTP 错误
		_, err = NewElasticSearchBuilder[elasticSummary](errData, "orders").GroupBy("region", "region").Count("total").Query(t.Context())
		if err == nil || !strings.Contains(err.Error(), "executing elasticsearch aggregate query") {
			t.Fatalf("expected wrapped composite query error, got %v", err)
		}
		// full post-processing 路径 HTTP 错误
		_, err = NewElasticSearchBuilder[elasticSummary](errData, "orders").GroupBy("region", "region").Count("total").OrderByDesc("total").Query(t.Context())
		if err == nil || !strings.Contains(err.Error(), "executing elasticsearch aggregate query") {
			t.Fatalf("expected wrapped full post-processing query error, got %v", err)
		}
	})
}

func TestElasticSearchBuilder_ConditionsAndHavingHelpers(t *testing.T) {
	t.Parallel()

	t.Run("all_condition_operators_structured", func(t *testing.T) {
		t.Parallel()
		mustSource := func(t *testing.T, cond Condition) map[string]any {
			t.Helper()
			src, err := elasticConditionQuery(cond).Source()
			qbtest.AssertNoError(t, err)
			raw, err := json.Marshal(src)
			qbtest.AssertNoError(t, err)
			return decodeESJSON(t, string(raw))
		}

		// 验证 bool.must(exists) + bool.must_not(...) 结构，拒绝扁平子串匹配
		assertExistsAndMustNot := func(t *testing.T, cond Condition, wantMustNotKey string) {
			t.Helper()
			doc := mustSource(t, cond)
			boolQ, ok := doc["bool"].(map[string]any)
			if !ok {
				t.Fatalf("%s: expected bool query, got %#v", cond.Op, doc)
			}
			must, ok := boolQ["must"].(map[string]any)
			if !ok || must["exists"].(map[string]any)["field"] != cond.Field {
				t.Fatalf("%s: expected exists in bool.must, got %#v", cond.Op, boolQ["must"])
			}
			mustNot, ok := boolQ["must_not"].(map[string]any)
			if !ok {
				t.Fatalf("%s: expected bool.must_not map, got %#v", cond.Op, boolQ["must_not"])
			}
			if _, has := mustNot[wantMustNotKey]; !has {
				t.Fatalf("%s: expected %q in bool.must_not, got %#v", cond.Op, wantMustNotKey, mustNot)
			}
		}

		assertExistsAndMustNot(t, Condition{Field: "status", Op: Ne, Value: "paid"}, "term")
		assertExistsAndMustNot(t, Condition{Field: "status", Op: NotIn, Value: []string{"paid"}}, "terms")
		assertExistsAndMustNot(t, Condition{Field: "name", Op: NotLike, Value: "A%"}, "wildcard")

		simpleCases := []struct {
			cond    Condition
			wantKey string
		}{
			{Condition{Field: "status", Op: Eq, Value: "paid"}, "term"},
			{Condition{Field: "amount", Op: Gt, Value: 10}, "range"},
			{Condition{Field: "amount", Op: Gte, Value: 10}, "range"},
			{Condition{Field: "amount", Op: Lt, Value: 100}, "range"},
			{Condition{Field: "amount", Op: Lte, Value: 100}, "range"},
			{Condition{Field: "amount", Op: Between, Value: Range{Start: 10, End: 20}}, "range"},
			{Condition{Field: "status", Op: In, Value: []string{"paid"}}, "terms"},
			{Condition{Field: "note", Op: Exists}, "exists"},
			{Condition{Field: "note", Op: IsNotNull}, "exists"},
			{Condition{Field: "note", Op: NotExists}, "bool"},
			{Condition{Field: "note", Op: IsNull}, "bool"},
			{Condition{Field: "name", Op: Like, Value: "A%"}, "wildcard"},
			{Condition{Field: "status", Op: Operator(255), Value: "paid"}, "term"},
		}
		for _, tc := range simpleCases {
			doc := mustSource(t, tc.cond)
			if _, ok := doc[tc.wantKey]; !ok {
				t.Fatalf("%s: expected top key %q in %#v", tc.cond.Op, tc.wantKey, doc)
			}
		}
	})

	t.Run("having_bucket_path_and_script_operators", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[elasticAdvancedSummary](newStubESData(), "orders")
		b.Count("total").
			CountIf("paid_total", "status = ?", "paid").
			Sum("amount", "raw_sum").
			SumIf("amount", "paid_amount", "status = ?", "paid")

		pathCases := []struct {
			alias string
			want  string
		}{
			{"total", "_count"},
			{"paid_total", "paid_total>_count"},
			{"raw_sum", "raw_sum"},
			{"paid_amount", "paid_amount>paid_amount"},
			{"unknown", "unknown"},
		}
		for _, tc := range pathCases {
			if got := b.elasticHavingBucketPath(tc.alias); got != tc.want {
				t.Errorf("elasticHavingBucketPath(%q) = %q, want %q", tc.alias, got, tc.want)
			}
		}
		if b.elasticHavingSupportsBucketSelector(Having{Alias: "unknown"}) {
			t.Fatal("unknown alias must not support bucket_selector")
		}

		opCases := []struct {
			op   Operator
			want string
		}{
			{Eq, "=="}, {Ne, "!="}, {Gt, ">"}, {Gte, ">="}, {Lt, "<"}, {Lte, "<="}, {Operator(255), "=="},
		}
		for _, tc := range opCases {
			if got := elasticScriptOperator(tc.op); got != tc.want {
				t.Errorf("elasticScriptOperator(%v) = %q, want %q", tc.op, got, tc.want)
			}
		}
	})
}

func TestElasticSearchBuilder_DecodeAndPostProcessing(t *testing.T) {
	t.Parallel()

	t.Run("grouped_conditional_and_scalar_decode", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		b.GroupBy("region.keyword", "region").
			Count("total").
			CountDistinct("customer.id", "buyer_count").
			Sum("amount", "amount_sum").
			SumDistinct("amount", "unique_amount_sum")

		root := json.RawMessage(`{
			"doc_count": 3,
			"_querybuilder_groups": {
				"buckets": [{
					"key": {"region": "east"},
					"doc_count": 2,
					"buyer_count": {"value": 2},
					"amount_sum": {"value": 42.5},
					"unique_amount_sum": {"value": 40.0}
				}]
			}
		}`)
		res, err := b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: root}})
		qbtest.AssertNoError(t, err)
		row := res.Rows[0]
		if row.Region != "east" || row.Total != 2 || row.BuyerCount != 2 || *row.Amount != 42.5 || *row.UniqueAmountSum != 40 {
			t.Fatalf("unexpected decoded row: %+v", row)
		}

		// 条件指标解码
		condB := NewElasticSearchBuilder[elasticAdvancedSummary](newStubESData(), "orders")
		condB.GroupBy("region.keyword", "region").Count("total").
			CountIf("paid_total", "status = ?", "paid").
			SumIf("amount", "paid_amount", "status = ?", "paid")
		condRoot := json.RawMessage(`{
			"doc_count": 4,
			"_querybuilder_groups": {
				"buckets": [{
					"key": {"region": "east"},
					"doc_count": 4,
					"paid_total": {"doc_count": 3},
					"paid_amount": {"doc_count": 3, "paid_amount": {"value": 42.5}}
				}]
			}
		}`)
		condRes, err := condB.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: condRoot}})
		qbtest.AssertNoError(t, err)
		if condRes.Rows[0].PaidTotal != 3 || *condRes.Rows[0].PaidAmount != 42.5 {
			t.Fatalf("unexpected conditional row: %+v", condRes.Rows[0])
		}

		// 标量空值解码
		scalarB := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		scalarB.Count("total").Sum("amount", "amount_sum")
		scalarRoot := json.RawMessage(`{"doc_count":0,"amount_sum":{"value":null}}`)
		scalarRes, err := scalarB.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: scalarRoot}})
		qbtest.AssertNoError(t, err)
		if len(scalarRes.Rows) != 1 || scalarRes.Rows[0].Total != 0 || scalarRes.Rows[0].Amount != nil {
			t.Fatalf("unexpected scalar row: %+v", scalarRes.Rows)
		}
	})

	t.Run("pagination_having_total_limit_and_mixed_case", func(t *testing.T) {
		t.Parallel()
		// 1) Offset pagination + start >= len returns empty
		b := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		b.GroupBy("region.keyword", "region").Count("total").SetStart(1).SetLimit(1)
		root := json.RawMessage(`{
			"doc_count": 9,
			"_querybuilder_groups": {
				"buckets": [
					{"key": {"region": "east"}, "doc_count": 3},
					{"key": {"region": "west"}, "doc_count": 2},
					{"key": {"region": "north"}, "doc_count": 4}
				]
			}
		}`)
		res, err := b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: root}})
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 1 || res.Total != 3 || res.Rows[0].Region != "west" {
			t.Fatalf("unexpected paged result: %+v", res)
		}
		b.SetStart(10)
		emptyPage, err := b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: root}})
		qbtest.AssertNoError(t, err)
		if len(emptyPage.Rows) != 0 || emptyPage.Total != 3 {
			t.Fatalf("expected empty page with total 3 when start>=len, got %+v", emptyPage)
		}

		// 2) needTotal=false
		b.SetStart(0).SetLimit(100).SetNeedTotal(false)
		noTotalRes, err := b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: root}})
		qbtest.AssertNoError(t, err)
		if len(noTotalRes.Rows) != 3 || noTotalRes.Total != 0 {
			t.Fatalf("expected 3 rows and total=0, got %+v", noTotalRes)
		}

		// 3) TotalLimit caps Total without bounding returned page rows
		b.SetNeedTotal(true).SetLimit(10).SetTotalLimit(2)
		cappedRes, err := b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: root}})
		qbtest.AssertNoError(t, err)
		if len(cappedRes.Rows) != 3 || cappedRes.Total != 2 {
			t.Fatalf("expected 3 rows with capped Total=2, got rows=%d total=%d", len(cappedRes.Rows), cappedRes.Total)
		}

		// 4) HAVING-only offset pagination
		havingOnly := NewElasticSearchBuilder[elasticAdvancedSummary](newStubESData(), "orders")
		havingOnly.GroupBy("region.keyword", "region").Count("total").Having("total >= ?", 2).SetStart(1).SetLimit(1)
		havingRoot := json.RawMessage(`{
			"doc_count": 10,
			"_querybuilder_groups": {
				"buckets": [
					{"key": {"region": "east"}, "doc_count": 1},
					{"key": {"region": "west"}, "doc_count": 3},
					{"key": {"region": "north"}, "doc_count": 2},
					{"key": {"region": "south"}, "doc_count": 4}
				]
			}
		}`)
		havingRes, err := havingOnly.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: havingRoot}})
		qbtest.AssertNoError(t, err)
		if len(havingRes.Rows) != 1 || havingRes.Total != 3 || havingRes.Rows[0].Region != "north" {
			t.Fatalf("unexpected having-only paged result: %+v", havingRes)
		}

		// 5) Full post-processing offset pagination + mixed-case alias canonicalization
		type mixedSummary struct {
			Region     string `json:"Region"`
			TotalCount int64  `json:"TotalCount"`
		}
		mixed := NewElasticSearchBuilder[mixedSummary](newStubESData(), "orders")
		mixed.GroupBy("region.keyword", "Region").Count("TotalCount").
			Having("totalcount >= ?", 2).OrderByDesc("TOTALCOUNT").OrderByDesc("region")
		qbtest.AssertNoError(t, mixed.prepareElasticSearch())
		mixedRoot := json.RawMessage(`{
			"doc_count": 7,
			"_querybuilder_groups": {
				"buckets": [
					{"key": {"Region": "east"}, "doc_count": 2},
					{"key": {"Region": "west"}, "doc_count": 1},
					{"key": {"Region": "north"}, "doc_count": 2},
					{"key": {"Region": "south"}, "doc_count": 4}
				]
			}
		}`)
		mixedRes, err := mixed.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: mixedRoot}})
		qbtest.AssertNoError(t, err)
		wantMixed := []mixedSummary{{Region: "south", TotalCount: 4}, {Region: "north", TotalCount: 2}, {Region: "east", TotalCount: 2}}
		if len(mixedRes.Rows) != len(wantMixed) {
			t.Fatalf("mixed rows=%d, want %d", len(mixedRes.Rows), len(wantMixed))
		}
		for i, want := range wantMixed {
			if *mixedRes.Rows[i] != want {
				t.Fatalf("row %d = %+v, want %+v", i, *mixedRes.Rows[i], want)
			}
		}
	})

	t.Run("sentinel_errors_and_row_unmarshal_error", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		b.GroupBy("region", "region").Count("total").Sum("amount", "amount_sum")

		_, err := b.decodeResult(nil)
		qbtest.AssertErrorIs(t, err, ErrAggEmptyResponse)

		_, err = b.decodeResult(&elastic.SearchResult{})
		qbtest.AssertErrorIs(t, err, ErrAggRootAggMissing)

		noGroups := json.RawMessage(`{"doc_count": 1}`)
		_, err = b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: noGroups}})
		qbtest.AssertErrorIs(t, err, ErrAggGroupAggMissing)

		missingBaseMetric := json.RawMessage(`{"doc_count":1,"_querybuilder_groups":{"buckets":[{"key":{"region":"east"},"doc_count":1}]}}`)
		_, err = b.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: missingBaseMetric}})
		qbtest.AssertErrorIs(t, err, ErrAggMetricMissing)

		condB := NewElasticSearchBuilder[elasticAdvancedSummary](newStubESData(), "orders")
		condB.CountIf("paid_total", "status = ?", "paid")
		_, err = condB.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: noGroups}})
		qbtest.AssertErrorIs(t, err, ErrAggMetricMissing)

		scriptB := NewElasticSearchBuilder[elasticSummary](newStubESData(), "orders")
		scriptB.SumDistinct("amount", "unique_amount_sum")
		_, err = scriptB.decodeResult(&elastic.SearchResult{Aggregations: elastic.Aggregations{elasticRootAggregation: noGroups}})
		qbtest.AssertErrorIs(t, err, ErrAggMetricMissing)

		type badRow struct {
			Region int `json:"region"`
		}
		_, err = decodeElasticRow[badRow](map[string]any{"region": "not-an-int"})
		if err == nil || !strings.Contains(err.Error(), "decoding elasticsearch aggregate row") {
			t.Fatalf("expected json unmarshal error, got %v", err)
		}
	})

	t.Run("sort_compare_numeric_and_composite_has_more", func(t *testing.T) {
		t.Parallel()
		// ASC 与 DESC 排序及 tie-breaker、无 order no-op
		b := NewElasticSearchBuilder[elasticSummary](nil, "orders")
		b.GroupByDesc("region", "region").Count("total")
		rows := []map[string]any{
			{"region": "west", "total": float64(1)},
			{"region": "north", "total": float64(2)},
			{"region": "east", "total": float64(2)},
		}
		b.sortElasticRowValues(rows) // 无显式 Orders 时保持原序
		if rows[0]["region"] != "west" {
			t.Fatalf("expected no-op sort when spec.Orders is empty, got %#v", rows)
		}

		b.OrderByDesc("total")
		b.sortElasticRowValues(rows)
		gotDesc := []any{rows[0]["region"], rows[1]["region"], rows[2]["region"]}
		if !reflect.DeepEqual(gotDesc, []any{"north", "east", "west"}) {
			t.Fatalf("DESC sort with group tie-breaker = %v", gotDesc)
		}

		b.SetOrders(Order{Alias: "total", Descending: false})
		b.sortElasticRowValues(rows)
		gotAsc := []any{rows[0]["region"], rows[1]["region"], rows[2]["region"]}
		if !reflect.DeepEqual(gotAsc, []any{"west", "north", "east"}) {
			t.Fatalf("ASC sort with group tie-breaker = %v", gotAsc)
		}

		// elasticCompareValues：nil、数值、字符串
		if elasticCompareValues(nil, nil) != 0 || elasticCompareValues(nil, 1) != -1 || elasticCompareValues(1, nil) != 1 ||
			elasticCompareValues(1, 2) != -1 || elasticCompareValues(2, 1) != 1 || elasticCompareValues(2, 2) != 0 ||
			elasticCompareValues("a", "b") != -1 || elasticCompareValues("b", "a") != 1 || elasticCompareValues("a", "a") != 0 {
			t.Fatal("elasticCompareValues mismatch")
		}

		// elasticCompareNumeric：全 6 比较操作符 + 非数值 + 未知操作符
		if !elasticCompareNumeric(5, Eq, 5) || !elasticCompareNumeric(5, Ne, 4) ||
			!elasticCompareNumeric(5, Gt, 4) || !elasticCompareNumeric(5, Gte, 5) ||
			!elasticCompareNumeric(4, Lt, 5) || !elasticCompareNumeric(5, Lte, 5) ||
			elasticCompareNumeric("x", Eq, 5) || elasticCompareNumeric(5, Eq, "x") ||
			elasticCompareNumeric(5, Operator(255), 5) {
			t.Fatal("elasticCompareNumeric mismatch")
		}

		// elasticNumber 全部受支持类型
		for _, v := range []any{
			json.Number("3.5"), float64(3.5), float32(3.5),
			int(3), int8(3), int16(3), int32(3), int64(3),
			uint(3), uint8(3), uint16(3), uint32(3), uint64(3),
		} {
			if _, ok := elasticNumber(v); !ok {
				t.Errorf("elasticNumber(%T) returned false", v)
			}
		}
		if _, ok := elasticNumber(json.Number("bad")); ok {
			t.Fatal("invalid json.Number should fail elasticNumber")
		}

		// elasticNumericValue 全部受支持类型 + 错误分支
		for _, v := range []any{
			json.Number("3.5"), float64(3.5), float32(3.5),
			int(3), int64(3), int32(3), uint(3), uint64(3), uint32(3),
		} {
			if _, err := elasticNumericValue(v, "m"); err != nil {
				t.Errorf("elasticNumericValue(%T) unexpected error: %v", v, err)
			}
		}
		if _, err := elasticNumericValue(json.Number("bad"), "m"); err == nil {
			t.Fatal("expected error for invalid json.Number")
		}
		if _, err := elasticNumericValue("str", "m"); err == nil {
			t.Fatal("expected error for non-numeric value")
		}

		// elasticCompositeHasMore
		after1 := map[string]any{"region": "east"}
		after2 := map[string]any{"region": "west"}
		if !elasticCompositeHasMore(nil, after1) || !elasticCompositeHasMore(after1, after2) ||
			elasticCompositeHasMore(after1, nil) || elasticCompositeHasMore(after1, map[string]any{}) ||
			elasticCompositeHasMore(after1, map[string]any{"region": "east"}) {
			t.Fatal("elasticCompositeHasMore mismatch")
		}
	})
}
