package agg

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type mongoSummary struct {
	Region     string  `bson:"region"`
	Total      int64   `bson:"total"`
	BuyerCount int64   `bson:"buyer_count"`
	Amount     float64 `bson:"amount_avg"`
}

func newStubMongoData() *core.DBProxy {
	return core.NewDBProxyWithAdapters(core.NewMongoAdapter(&mongo.Collection{}))
}

func decodeMongoExplain(t testing.TB, explanation string) map[string]any {
	t.Helper()
	var payload map[string]any
	qbtest.AssertNoError(t, json.Unmarshal([]byte(explanation), &payload))
	return payload
}

func mustJSONMap(t testing.TB, value any, label string) map[string]any {
	t.Helper()
	m, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s: expected map[string]any, got %T (%#v)", label, value, value)
	}
	return m
}

func mustJSONSlice(t testing.TB, value any, label string) []any {
	t.Helper()
	s, ok := value.([]any)
	if !ok {
		t.Fatalf("%s: expected []any, got %T (%#v)", label, value, value)
	}
	return s
}

func mongoStageKey(t testing.TB, stage any) string {
	t.Helper()
	mapped := mustJSONMap(t, stage, "pipeline stage")
	if len(mapped) != 1 {
		t.Fatalf("expected single-key stage, got %#v", stage)
	}
	for key := range mapped {
		return key
	}
	return ""
}

func mongoStageKeys(t testing.TB, pipeline []any) []string {
	t.Helper()
	keys := make([]string, len(pipeline))
	for i, stage := range pipeline {
		keys[i] = mongoStageKey(t, stage)
	}
	return keys
}

func mongoNumberString(t testing.TB, value any, label string) string {
	t.Helper()
	mapped := mustJSONMap(t, value, label)
	for _, key := range []string{"$numberLong", "$numberInt", "$numberDouble"} {
		if number, ok := mapped[key].(string); ok {
			return number
		}
	}
	t.Fatalf("%s: expected ExtJSON number, got %#v", label, value)
	return ""
}

func TestMongoBuilder_CloneAndBSONCloning(t *testing.T) {
	t.Parallel()

	t.Run("clone_isolates_nested_filter_spec_and_self", func(t *testing.T) {
		t.Parallel()
		original := NewMongoBuilder[mongoSummary](newStubMongoData())
		original.SetFilter(bson.D{
			{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{"paid", "settled"}}}},
			{Key: "meta", Value: bson.M{"tags": []any{"a", map[string]any{"k": "v"}}}},
		})
		original.Count("total")

		cloned := original.Clone()
		clonedNested := cloned.filter[0].Value.(bson.D)
		clonedNested[0].Value.(bson.A)[0] = "refunded"
		clonedNested[0].Key = "$nin"

		clonedMeta := cloned.filter[1].Value.(bson.M)
		clonedTags := clonedMeta["tags"].([]any)
		clonedTags[0] = "changed"
		clonedTags[1].(map[string]any)["k"] = "mutated"
		cloned.GroupBy("region", "region")

		origNested := original.filter[0].Value.(bson.D)
		if origNested[0].Key != "$in" || origNested[0].Value.(bson.A)[0] != "paid" {
			t.Fatalf("nested bson.D/bson.A shared with original: %#v", original.filter)
		}
		origTags := original.filter[1].Value.(bson.M)["tags"].([]any)
		if origTags[0] != "a" || origTags[1].(map[string]any)["k"] != "v" {
			t.Fatalf("nested bson.M/slice/map shared with original: %#v", original.filter)
		}
		if len(original.Meta().Spec.Groups) != 0 {
			t.Fatalf("clone spec leaked to original: %#v", original.Meta().Spec)
		}

		// 验证 Clone 重绑定 self
		var seen Querier[mongoSummary]
		cloned.Use(func(_ context.Context, q Querier[mongoSummary], _ Handler[mongoSummary]) (*Result[mongoSummary], error) {
			seen = q
			return &Result[mongoSummary]{}, nil
		})
		_, err := cloned.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if seen != cloned {
			t.Fatalf("expected cloned querier in middleware, got %v", seen)
		}
	})

	t.Run("cloneBSONValue_preserves_typed_nils", func(t *testing.T) {
		t.Parallel()
		if got := cloneBSONDocument(nil); got != nil {
			t.Fatalf("expected nil bson.D, got %#v", got)
		}
		if got := cloneBSONArray(nil); got != nil {
			t.Fatalf("expected nil bson.A, got %#v", got)
		}
		if got := cloneBSONValue(bson.M(nil)); got.(bson.M) != nil {
			t.Fatalf("expected nil bson.M, got %#v", got)
		}
		if got := cloneBSONValue([]any(nil)); got.([]any) != nil {
			t.Fatalf("expected nil []any, got %#v", got)
		}
		if got := cloneBSONValue(map[string]any(nil)); got.(map[string]any) != nil {
			t.Fatalf("expected nil map[string]any, got %#v", got)
		}
	})
}

func TestMongoBuilder_Explain(t *testing.T) {
	t.Parallel()

	t.Run("grouped_metrics_filter_and_sort", func(t *testing.T) {
		t.Parallel()
		builder := NewMongoBuilder[mongoSummary](newStubMongoData())
		builder.SetFilter(bson.D{{Key: "status", Value: "paid"}})
		builder.GroupByDesc("region", "region").
			GroupBy("channel", "channel").
			Count("total").
			Sum("amount", "amount_sum").
			Avg("amount", "amount_avg").
			Min("amount", "amount_min").
			Max("amount", "amount_max").
			SetLimit(25)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		payload := decodeMongoExplain(t, explanation)
		pipeline := mustJSONSlice(t, payload["pipeline"], "pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, pipeline), []string{"$match", "$group", "$project", "$sort", "$limit"})

		group := mustJSONMap(t, mustJSONMap(t, pipeline[1], "$group stage")["$group"], "$group")
		for alias, op := range map[string]string{
			"total": "$sum", "amount_sum": "$sum", "amount_avg": "$avg", "amount_min": "$min", "amount_max": "$max",
		} {
			acc := mustJSONMap(t, group[alias], "accumulator "+alias)
			if _, ok := acc[op]; !ok {
				t.Fatalf("expected %s to use %s, got %#v", alias, op, acc)
			}
		}

		sortStage := mustJSONMap(t, mustJSONMap(t, pipeline[3], "$sort stage")["$sort"], "$sort")
		if mongoNumberString(t, sortStage["region"], "sort.region") != "-1" ||
			mongoNumberString(t, sortStage["channel"], "sort.channel") != "1" {
			t.Fatalf("unexpected $sort stage: %#v", sortStage)
		}
	})

	t.Run("scalar_query_omits_match_sort_limit_and_total_pipeline", func(t *testing.T) {
		t.Parallel()
		builder := NewMongoBuilder[mongoSummary](newStubMongoData())
		builder.Count("total").Sum("amount", "amount_sum")

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		payload := decodeMongoExplain(t, explanation)
		if _, has := payload["total_pipeline"]; has {
			t.Fatal("scalar query must not include total_pipeline")
		}
		pipeline := mustJSONSlice(t, payload["pipeline"], "pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, pipeline), []string{"$group", "$project"})
		group := mustJSONMap(t, mustJSONMap(t, pipeline[0], "$group stage")["$group"], "$group")
		if group["_id"] != nil {
			t.Fatalf("expected scalar $group._id to be nil, got %#v", group["_id"])
		}
	})

	t.Run("distinct_metrics_use_addToSet_without_facet", func(t *testing.T) {
		t.Parallel()
		builder := NewMongoBuilder[mongoSummary](newStubMongoData())
		builder.SetFilter(bson.D{{Key: "status", Value: "paid"}})
		builder.GroupByDesc("region", "region").
			Count("total").
			CountDistinct("customer.id", "buyer_count").
			SumDistinct("amount", "unique_amount_sum").
			SetLimit(10)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		if strings.Contains(explanation, `"$facet"`) {
			t.Fatalf("distinct metrics must not use $facet: %s", explanation)
		}
		payload := decodeMongoExplain(t, explanation)
		pipeline := mustJSONSlice(t, payload["pipeline"], "pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, pipeline), []string{"$match", "$group", "$project", "$sort", "$limit"})

		group := mustJSONMap(t, mustJSONMap(t, pipeline[1], "$group stage")["$group"], "$group")
		if _, ok := mustJSONMap(t, group["buyer_count"], "buyer_count")["$addToSet"]; !ok {
			t.Fatalf("expected CountDistinct to use $addToSet: %#v", group["buyer_count"])
		}
		if _, ok := mustJSONMap(t, group["unique_amount_sum"], "unique_amount_sum")["$addToSet"]; !ok {
			t.Fatalf("expected SumDistinct to use $addToSet: %#v", group["unique_amount_sum"])
		}

		project := mustJSONMap(t, mustJSONMap(t, pipeline[2], "$project stage")["$project"], "$project")
		if _, ok := mustJSONMap(t, project["buyer_count"], "project.buyer_count")["$size"]; !ok {
			t.Fatalf("expected CountDistinct projection $size: %#v", project["buyer_count"])
		}
		if _, ok := mustJSONMap(t, project["unique_amount_sum"], "project.unique_amount_sum")["$sum"]; !ok {
			t.Fatalf("expected SumDistinct projection $sum: %#v", project["unique_amount_sum"])
		}
	})

	t.Run("conditional_metrics_having_and_group_key_tie_breaker", func(t *testing.T) {
		t.Parallel()
		builder := NewMongoBuilder[mongoSummary](newStubMongoData())
		builder.GroupBy("region", "region").
			GroupBy("channel", "channel").
			Count("total").
			CountIf("paid_total", "status = ?", "paid").
			SumIf("amount", "paid_amount", "status = ?", "paid").
			Having("paid_amount >= ?", 100).
			OrderByDesc("paid_amount").
			SetLimit(5)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		payload := decodeMongoExplain(t, explanation)
		pipeline := mustJSONSlice(t, payload["pipeline"], "pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, pipeline), []string{"$match", "$group", "$project", "$match", "$sort", "$limit"})

		group := mustJSONMap(t, mustJSONMap(t, pipeline[1], "$group stage")["$group"], "$group")
		paidSum := mustJSONMap(t, mustJSONMap(t, group["paid_total"], "paid_total")["$sum"], "paid_total.$sum")
		if _, ok := paidSum["$cond"]; !ok {
			t.Fatalf("expected CountIf to use $cond: %#v", paidSum)
		}

		// 验证 $sort 保留显式排序并追加分组键打破并列（有序检查）
		directPipeline := builder.appendHavingSortAndPagination(nil)
		sortDoc, ok := directPipeline[1][0].Value.(bson.D)
		if !ok {
			t.Fatalf("expected bson.D $sort, got %#v", directPipeline[1][0].Value)
		}
		wantSort := bson.D{{Key: "paid_amount", Value: -1}, {Key: "region", Value: 1}, {Key: "channel", Value: 1}}
		if !reflect.DeepEqual(sortDoc, wantSort) {
			t.Fatalf("$sort = %#v, want %#v", sortDoc, wantSort)
		}
	})

	t.Run("date_groups_and_plan_flags", func(t *testing.T) {
		t.Parallel()
		builder := NewMongoBuilder[mongoSummary](newStubMongoData())
		builder.GroupByDateWithTimeZone("created_at", "created_day", TimeIntervalDay, "Asia/Shanghai").
			GroupByDate("updated_at", "updated_week", TimeIntervalWeek).
			CountIf("paid_total", "status IN ?", []string{"paid", "settled"}).
			SumIf("amount", "mid_amount", "amount BETWEEN ? AND ?", Range{Start: 10, End: 20}).
			CountIf("named_total", "customer.name LIKE ?", "A%").
			SetLimit(5)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		payload := decodeMongoExplain(t, explanation)
		pipeline := mustJSONSlice(t, payload["pipeline"], "pipeline")
		groupID := mustJSONMap(t, mustJSONMap(t, mustJSONMap(t, pipeline[1], "$group")["$group"], "$group")["_id"], "_id")

		dayTrunc := mustJSONMap(t, mustJSONMap(t, groupID["created_day"], "created_day")["$dateTrunc"], "day.$dateTrunc")
		if dayTrunc["unit"] != "day" || dayTrunc["timezone"] != "Asia/Shanghai" {
			t.Fatalf("unexpected day $dateTrunc: %#v", dayTrunc)
		}
		weekTrunc := mustJSONMap(t, mustJSONMap(t, groupID["updated_week"], "updated_week")["$dateTrunc"], "week.$dateTrunc")
		if weekTrunc["unit"] != "week" || weekTrunc["startOfWeek"] != "monday" {
			t.Fatalf("unexpected week $dateTrunc: %#v", weekTrunc)
		}

		plan := mustJSONMap(t, payload["plan"], "plan")
		gotFlagsStr := mongoNumberString(t, plan["flags"], "plan.flags")
		wantFlags := PlanHasConditionalMetrics | PlanHasDateGroups | PlanHasDialectDateBuckets
		if gotFlagsStr != strconv.FormatUint(uint64(wantFlags), 10) {
			t.Fatalf("plan flags = %s, want %d", gotFlagsStr, wantFlags)
		}
	})

	t.Run("pagination_need_total_and_total_limit_order", func(t *testing.T) {
		t.Parallel()
		// 1) needTotal=true, uncapped
		uncapped := NewMongoBuilder[mongoSummary](newStubMongoData())
		uncapped.SetFilter(bson.D{{Key: "status", Value: "paid"}})
		uncapped.GroupBy("region", "region").Count("total").Having("total >= ?", 3).SetStart(10).SetLimit(5)

		uncappedPayload := decodeMongoExplain(t, mustExplainMongo(t, uncapped))
		rowsPipe := mustJSONSlice(t, uncappedPayload["pipeline"], "pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, rowsPipe), []string{"$match", "$group", "$project", "$match", "$sort", "$skip", "$limit"})
		if mongoNumberString(t, mustJSONMap(t, rowsPipe[5], "$skip")["$skip"], "$skip") != "10" ||
			mongoNumberString(t, mustJSONMap(t, rowsPipe[6], "$limit")["$limit"], "$limit") != "5" {
			t.Fatalf("unexpected pagination stages: %#v %#v", rowsPipe[5], rowsPipe[6])
		}
		uncappedTotal := mustJSONSlice(t, uncappedPayload["total_pipeline"], "total_pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, uncappedTotal), []string{"$match", "$group", "$project", "$match", "$count"})

		// 2) needTotal=true, totalLimit=10：精确断言 $limit:10 位于 $count 之前
		capped := NewMongoBuilder[mongoSummary](newStubMongoData())
		capped.GroupBy("region", "region").Count("total").Having("total >= ?", 3).SetLimit(5).SetTotalLimit(10)
		cappedPayload := decodeMongoExplain(t, mustExplainMongo(t, capped))
		cappedTotal := mustJSONSlice(t, cappedPayload["total_pipeline"], "capped total_pipeline")
		qbtest.AssertStringSliceEqual(t, mongoStageKeys(t, cappedTotal), []string{"$match", "$group", "$project", "$match", "$limit", "$count"})
		if got := mongoNumberString(t, mustJSONMap(t, cappedTotal[4], "$limit")["$limit"], "total $limit"); got != "10" {
			t.Fatalf("expected total_pipeline $limit=10, got %s", got)
		}

		// 3) needTotal=false：无 total_pipeline
		noTotal := NewMongoBuilder[mongoSummary](newStubMongoData())
		noTotal.GroupBy("region", "region").Count("total").SetNeedTotal(false).SetLimit(5)
		noTotalPayload := decodeMongoExplain(t, mustExplainMongo(t, noTotal))
		if _, ok := noTotalPayload["total_pipeline"]; ok {
			t.Fatal("expected total_pipeline to be absent when needTotal=false")
		}
	})

	t.Run("errors_and_options", func(t *testing.T) {
		t.Parallel()
		_, err := NewMongoBuilder[mongoSummary](nil).Count("total").Explain(t.Context())
		qbtest.AssertErrorIs(t, err, core.ErrDataNotConfigured)

		_, err = NewMongoBuilder[mongoSummary](newStubMongoData()).Explain(t.Context())
		qbtest.AssertErrorIs(t, err, ErrInvalidSpec)

		_, err = NewMongoBuilder[mongoSummary](nil).Count("total").Query(t.Context())
		qbtest.AssertErrorIs(t, err, core.ErrDataNotConfigured)

		if opts := mongoAllowDiskUse(); opts == nil {
			t.Fatal("expected non-nil AggregateOptionsBuilder")
		}
	})
}

func mustExplainMongo[A any](t testing.TB, b *MongoBuilder[A]) string {
	t.Helper()
	out, err := b.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	return out
}

func TestMongoBuilder_ConditionMatchAndExpr(t *testing.T) {
	t.Parallel()

	builder := NewMongoBuilder[mongoSummary](newStubMongoData())
	presentMatch := func(field string) bson.D {
		return bson.D{{Key: field, Value: bson.D{{Key: "$exists", Value: true}, {Key: "$ne", Value: nil}}}}
	}
	presentExpr := func(field string) bson.D {
		ref := "$" + field
		return bson.D{{Key: "$and", Value: bson.A{
			bson.D{{Key: "$ne", Value: bson.A{bson.D{{Key: "$type", Value: ref}}, "missing"}}},
			bson.D{{Key: "$ne", Value: bson.A{ref, nil}}},
		}}}
	}

	cases := []struct {
		name      string
		cond      Condition
		wantMatch bson.D
		wantExpr  any
	}{
		{
			name:      "eq",
			cond:      Condition{Field: "status", Op: Eq, Value: "paid"},
			wantMatch: bson.D{{Key: "$expr", Value: bson.D{{Key: "$eq", Value: bson.A{"$status", "paid"}}}}},
			wantExpr:  bson.D{{Key: "$eq", Value: bson.A{"$status", "paid"}}},
		},
		{
			name: "ne",
			cond: Condition{Field: "status", Op: Ne, Value: "paid"},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("status"),
				bson.D{{Key: "$expr", Value: bson.D{{Key: "$ne", Value: bson.A{"$status", "paid"}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("status"),
				bson.D{{Key: "$ne", Value: bson.A{"$status", "paid"}}},
			}}},
		},
		{
			name: "gt",
			cond: Condition{Field: "score", Op: Gt, Value: 60},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("score"),
				bson.D{{Key: "$expr", Value: bson.D{{Key: "$gt", Value: bson.A{"$score", 60}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("score"),
				bson.D{{Key: "$gt", Value: bson.A{"$score", 60}}},
			}}},
		},
		{
			name: "gte",
			cond: Condition{Field: "score", Op: Gte, Value: 60},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("score"),
				bson.D{{Key: "$expr", Value: bson.D{{Key: "$gte", Value: bson.A{"$score", 60}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("score"),
				bson.D{{Key: "$gte", Value: bson.A{"$score", 60}}},
			}}},
		},
		{
			name: "lt",
			cond: Condition{Field: "score", Op: Lt, Value: 60},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("score"),
				bson.D{{Key: "$expr", Value: bson.D{{Key: "$lt", Value: bson.A{"$score", 60}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("score"),
				bson.D{{Key: "$lt", Value: bson.A{"$score", 60}}},
			}}},
		},
		{
			name: "lte",
			cond: Condition{Field: "score", Op: Lte, Value: 60},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("score"),
				bson.D{{Key: "$expr", Value: bson.D{{Key: "$lte", Value: bson.A{"$score", 60}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("score"),
				bson.D{{Key: "$lte", Value: bson.A{"$score", 60}}},
			}}},
		},
		{
			name:      "in",
			cond:      Condition{Field: "status", Op: In, Value: []string{"paid", "settled"}},
			wantMatch: bson.D{{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{"paid", "settled"}}}}},
			wantExpr:  bson.D{{Key: "$in", Value: bson.A{"$status", bson.A{"paid", "settled"}}}},
		},
		{
			name: "not_in",
			cond: Condition{Field: "status", Op: NotIn, Value: []string{"refunded"}},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("status"),
				bson.D{{Key: "status", Value: bson.D{{Key: "$nin", Value: bson.A{"refunded"}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("status"),
				bson.D{{Key: "$not", Value: bson.D{{Key: "$in", Value: bson.A{"$status", bson.A{"refunded"}}}}}},
			}}},
		},
		{
			name: "between",
			cond: Condition{Field: "score", Op: Between, Value: Range{Start: 10, End: 60}},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("score"),
				bson.D{{Key: "$expr", Value: bson.D{{Key: "$and", Value: bson.A{
					bson.D{{Key: "$gte", Value: bson.A{"$score", 10}}},
					bson.D{{Key: "$lte", Value: bson.A{"$score", 60}}},
				}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("score"),
				bson.D{{Key: "$gte", Value: bson.A{"$score", 10}}},
				bson.D{{Key: "$lte", Value: bson.A{"$score", 60}}},
			}}},
		},
		{
			name:      "exists",
			cond:      Condition{Field: "paid_at", Op: Exists},
			wantMatch: presentMatch("paid_at"),
			wantExpr:  presentExpr("paid_at"),
		},
		{
			name:      "is_not_null",
			cond:      Condition{Field: "paid_at", Op: IsNotNull},
			wantMatch: presentMatch("paid_at"),
			wantExpr:  presentExpr("paid_at"),
		},
		{
			name: "not_exists",
			cond: Condition{Field: "paid_at", Op: NotExists},
			wantMatch: bson.D{{Key: "$or", Value: bson.A{
				bson.D{{Key: "paid_at", Value: bson.D{{Key: "$exists", Value: false}}}},
				bson.D{{Key: "paid_at", Value: nil}},
			}}},
			wantExpr: bson.D{{Key: "$not", Value: presentExpr("paid_at")}},
		},
		{
			name: "is_null",
			cond: Condition{Field: "paid_at", Op: IsNull},
			wantMatch: bson.D{{Key: "$or", Value: bson.A{
				bson.D{{Key: "paid_at", Value: bson.D{{Key: "$exists", Value: false}}}},
				bson.D{{Key: "paid_at", Value: nil}},
			}}},
			wantExpr: bson.D{{Key: "$not", Value: presentExpr("paid_at")}},
		},
		{
			name:      "like",
			cond:      Condition{Field: "customer.name", Op: Like, Value: "A%"},
			wantMatch: bson.D{{Key: "customer.name", Value: bson.D{{Key: "$regex", Value: "^A.*$"}}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("customer.name"),
				bson.D{{Key: "$regexMatch", Value: bson.D{
					{Key: "input", Value: bson.D{{Key: "$toString", Value: "$customer.name"}}},
					{Key: "regex", Value: "^A.*$"},
				}}},
			}}},
		},
		{
			name: "not_like",
			cond: Condition{Field: "customer.name", Op: NotLike, Value: "A%"},
			wantMatch: bson.D{{Key: "$and", Value: bson.A{
				presentMatch("customer.name"),
				bson.D{{Key: "customer.name", Value: bson.D{{Key: "$not", Value: bson.D{{Key: "$regex", Value: "^A.*$"}}}}}},
			}}},
			wantExpr: bson.D{{Key: "$and", Value: bson.A{
				presentExpr("customer.name"),
				bson.D{{Key: "$not", Value: bson.D{{Key: "$regexMatch", Value: bson.D{
					{Key: "input", Value: bson.D{{Key: "$toString", Value: "$customer.name"}}},
					{Key: "regex", Value: "^A.*$"},
				}}}}},
			}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := builder.buildConditionMatch(tc.cond); !reflect.DeepEqual(got, tc.wantMatch) {
				t.Fatalf("buildConditionMatch = %#v\nwant %#v", got, tc.wantMatch)
			}
			if got := mongoConditionExpr(tc.cond); !reflect.DeepEqual(got, tc.wantExpr) {
				t.Fatalf("mongoConditionExpr = %#v\nwant %#v", got, tc.wantExpr)
			}
		})
	}

	t.Run("having_clause_and_helpers", func(t *testing.T) {
		t.Parallel()
		gotNe := builder.buildHavingClause(Having{Alias: "paid_amount", Op: Ne, Value: 100})
		wantNe := bson.D{{Key: "$and", Value: bson.A{
			presentMatch("paid_amount"),
			bson.D{{Key: "paid_amount", Value: bson.D{{Key: "$ne", Value: 100}}}},
		}}}
		if !reflect.DeepEqual(gotNe, wantNe) {
			t.Fatalf("buildHavingClause(Ne) = %#v, want %#v", gotNe, wantNe)
		}

		gotGte := builder.buildHavingClause(Having{Alias: "paid_amount", Op: Gte, Value: 100})
		wantGte := bson.D{{Key: "paid_amount", Value: bson.D{{Key: "$gte", Value: 100}}}}
		if !reflect.DeepEqual(gotGte, wantGte) {
			t.Fatalf("buildHavingClause(Gte) = %#v, want %#v", gotGte, wantGte)
		}

		if got := mongoOperator(Operator(255)); got != "$eq" {
			t.Fatalf("mongoOperator fallback = %q, want $eq", got)
		}
		if got := mergeMongoClauses(nil); len(got) != 0 {
			t.Fatalf("mergeMongoClauses(nil) = %#v, want empty", got)
		}
	})
}
