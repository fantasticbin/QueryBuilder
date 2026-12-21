package builder

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type MongoTestEntity struct {
	ID   uint32 `bson:"id"`
	Name string `bson:"name"`
	Age  int    `bson:"age"`
}

func resolveMongoFindOptions(t testing.TB, b *options.FindOptionsBuilder) *options.FindOptions {
	t.Helper()
	opts := &options.FindOptions{}
	for _, fn := range b.List() {
		qbtest.AssertNoError(t, fn(opts))
	}
	return opts
}

func TestMongoBuilder_DefaultsAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("defaults_via_query_meta", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
		meta := b.GetQueryMeta()
		if meta.DataSource != MongoDB || meta.Limit != defaultLimit || !meta.NeedPagination || !meta.NeedTotal {
			t.Fatalf("unexpected default meta: %+v", meta)
		}
	})

	t.Run("total_limit_and_hooks_passthrough", func(t *testing.T) {
		t.Parallel()
		var beforeCalled, afterCalled bool
		b := NewMongoBuilder[MongoTestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
		b.SetTotalLimit(500).
			SetBeforeQueryHook(func(ctx context.Context) context.Context {
				beforeCalled = true
				return ctx
			}).
			SetAfterQueryHook(func(context.Context, core.Result[MongoTestEntity], error) {
				afterCalled = true
			}).
			Use(qbtest.EmptyListMiddleware[MongoTestEntity, Querier[MongoTestEntity]]())

		_, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if !beforeCalled || !afterCalled || b.GetQueryMeta().TotalLimit != 500 {
			t.Fatalf("expected hooks and totalLimit=500, got before=%v after=%v totalLimit=%d", beforeCalled, afterCalled, b.GetQueryMeta().TotalLimit)
		}
	})
}

func TestMongoBuilder_Clone_DeepCopyIsolation(t *testing.T) {
	t.Parallel()

	orig := NewMongoBuilder[MongoTestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))).
		SetFilter(MongoFilter{{Key: "status", Value: "active"}}).
		SetSort(MongoSort{{Key: "id", Value: 1}})
	orig.SetLimit(20).SetFields("id", "name")

	cloned := orig.Clone()
	// 原地修改 cloned 的 bson.D 元素，真正验证底层切片深拷贝（而非替换 slice header）
	cloned.filter[0].Value = "deleted"
	cloned.sort[0].Value = -1

	origDSL, err := orig.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	clonedDSL, err := cloned.Explain(t.Context())
	qbtest.AssertNoError(t, err)

	var origDoc, clonedDoc map[string]any
	qbtest.AssertNoError(t, json.Unmarshal([]byte(origDSL), &origDoc))
	qbtest.AssertNoError(t, json.Unmarshal([]byte(clonedDSL), &clonedDoc))

	origFilter, ok := origDoc["filter"].(map[string]any)
	if !ok {
		t.Fatalf("expected filter map, got %T (%#v)", origDoc["filter"], origDoc["filter"])
	}
	clonedFilter, ok := clonedDoc["filter"].(map[string]any)
	if !ok {
		t.Fatalf("expected cloned filter map, got %T (%#v)", clonedDoc["filter"], clonedDoc["filter"])
	}
	if origFilter["status"] != "active" || clonedFilter["status"] != "deleted" {
		t.Fatalf("expected filter deep copy isolation, orig=%v cloned=%v", origFilter, clonedFilter)
	}
	origSort, ok := origDoc["sort"].(map[string]any)
	if !ok {
		t.Fatalf("expected sort map, got %T (%#v)", origDoc["sort"], origDoc["sort"])
	}
	clonedSort, ok := clonedDoc["sort"].(map[string]any)
	if !ok {
		t.Fatalf("expected cloned sort map, got %T (%#v)", clonedDoc["sort"], clonedDoc["sort"])
	}
	if origSort["id"] != float64(1) || clonedSort["id"] != float64(-1) {
		t.Fatalf("expected sort deep copy isolation, orig=%v cloned=%v", origSort, clonedSort)
	}
}

func TestMongoBuilder_BuildListFindOptions(t *testing.T) {
	t.Parallel()

	t.Run("omits_nil_sort_and_projection_with_default_pagination", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
		opts := resolveMongoFindOptions(t, b.buildListFindOptions())
		if opts.Sort != nil || opts.Projection != nil {
			t.Fatalf("expected nil sort and projection, got sort=%#v projection=%#v", opts.Sort, opts.Projection)
		}
		if opts.Skip == nil || *opts.Skip != 0 || opts.Limit == nil || *opts.Limit != defaultLimit {
			t.Fatalf("expected default skip=0 limit=%d, got skip=%v limit=%v", defaultLimit, opts.Skip, opts.Limit)
		}
	})

	t.Run("sets_sort_projection_and_pagination", func(t *testing.T) {
		t.Parallel()
		sort := MongoSort{{Key: "id", Value: 1}, {Key: "age", Value: -1}}
		b := NewMongoBuilder[MongoTestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))).SetSort(sort)
		b.SetFields("id", "name").SetStart(5).SetLimit(10)

		opts := resolveMongoFindOptions(t, b.buildListFindOptions())
		gotSort, ok := opts.Sort.(MongoSort)
		if !ok || !reflect.DeepEqual(gotSort, sort) {
			t.Fatalf("expected sort %#v, got %#v", sort, opts.Sort)
		}
		wantProj := bson.D{{Key: "id", Value: 1}, {Key: "name", Value: 1}}
		gotProj, ok := opts.Projection.(bson.D)
		if !ok || !reflect.DeepEqual(gotProj, wantProj) {
			t.Fatalf("expected projection %#v, got %#v", wantProj, opts.Projection)
		}
		if opts.Skip == nil || *opts.Skip != 5 || opts.Limit == nil || *opts.Limit != 10 {
			t.Fatalf("expected skip=5 limit=10, got skip=%v limit=%v", opts.Skip, opts.Limit)
		}
	})

	t.Run("pagination_disabled_omits_skip_and_limit", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
		b.SetStart(5).SetLimit(10).SetNeedPagination(false)
		opts := resolveMongoFindOptions(t, b.buildListFindOptions())
		if opts.Skip != nil || opts.Limit != nil {
			t.Fatalf("expected no skip/limit when pagination disabled, got skip=%v limit=%v", opts.Skip, opts.Limit)
		}
	})
}

func TestMongoBuilder_Explain(t *testing.T) {
	t.Parallel()

	proxy := NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))

	t.Run("list_mode_defaults_nil_filter_and_omits_sort", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](proxy)
		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)

		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		if filter, ok := parsed["filter"].(map[string]any); !ok || len(filter) != 0 {
			t.Fatalf("expected empty filter object, got %#v", parsed["filter"])
		}
		if _, hasSort := parsed["sort"]; hasSort {
			t.Fatalf("expected sort omitted when unset, got %#v", parsed["sort"])
		}
		if _, hasProj := parsed["projection"]; hasProj {
			t.Fatalf("expected projection omitted when unset, got %#v", parsed["projection"])
		}
		if parsed["skip"] != float64(0) || parsed["limit"] != float64(defaultLimit) {
			t.Fatalf("unexpected skip/limit: %#v", parsed)
		}
	})

	t.Run("list_mode_full_options", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](proxy).
			SetFilter(MongoFilter{{Key: "age", Value: bson.D{{Key: "$gte", Value: 18}}}}).
			SetSort(MongoSort{{Key: "id", Value: 1}, {Key: "age", Value: -1}})
		b.SetFields("id", "name").SetStart(5).SetLimit(20)

		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)

		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		filter, ok := parsed["filter"].(map[string]any)
		if !ok || len(filter) != 1 {
			t.Fatalf("expected 1 filter entry, got %#v", parsed["filter"])
		}
		sortMap, ok := parsed["sort"].(map[string]any)
		if !ok || sortMap["id"] != float64(1) || sortMap["age"] != float64(-1) {
			t.Fatalf("expected sort {id:1, age:-1}, got %#v", parsed["sort"])
		}
		projMap, ok := parsed["projection"].(map[string]any)
		if !ok || projMap["id"] != float64(1) || projMap["name"] != float64(1) || len(projMap) != 2 {
			t.Fatalf("expected projection {id:1, name:1}, got %#v", parsed["projection"])
		}
		if parsed["skip"] != float64(5) || parsed["limit"] != float64(20) {
			t.Fatalf("unexpected skip/limit: %#v", parsed)
		}
	})

	t.Run("list_mode_pagination_disabled", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](proxy)
		b.SetNeedPagination(false)
		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)

		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		if _, ok := parsed["skip"]; ok {
			t.Fatalf("expected skip omitted, got %#v", parsed["skip"])
		}
		if _, ok := parsed["limit"]; ok {
			t.Fatalf("expected limit omitted, got %#v", parsed["limit"])
		}
	})

	t.Run("cursor_mode_includes_cursor_sort_and_projection", func(t *testing.T) {
		t.Parallel()
		b := NewMongoBuilder[MongoTestEntity](proxy).
			SetFilter(MongoFilter{{Key: "status", Value: "active"}}).
			SetSort(MongoSort{{Key: "id", Value: -1}, {Key: "age", Value: 1}})
		b.SetFields("name").SetCursorField("-created_at", "id").SetLimit(25)

		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)

		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		if parsed["mode"] != "cursor" || parsed["limit"] != float64(25) {
			t.Fatalf("unexpected cursor explain header: %#v", parsed)
		}
		// sort 应包含 created_at:-1, id:1（游标字段优先），再追加不重复的辅助排序 age:1
		sortMap, ok := parsed["sort"].(map[string]any)
		if !ok || len(sortMap) != 3 || sortMap["created_at"] != float64(-1) || sortMap["id"] != float64(1) || sortMap["age"] != float64(1) {
			t.Fatalf("expected 3 deduped sort entries, got %#v", parsed["sort"])
		}
		// projection 应自动补齐游标字段 created_at、id
		projMap, ok := parsed["projection"].(map[string]any)
		if !ok || len(projMap) != 3 || projMap["name"] != float64(1) || projMap["created_at"] != float64(1) || projMap["id"] != float64(1) {
			t.Fatalf("expected 3 projection entries (name + created_at + id), got %#v", parsed["projection"])
		}
	})
}

func TestMongoBuilder_BuildCursorSortAndProjection(t *testing.T) {
	t.Parallel()

	proxy := NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{}))

	t.Run("build_cursor_sort", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name         string
			cursorFields []string
			auxSort      MongoSort
			want         bson.D
		}{
			{
				name:         "mixed_directions",
				cursorFields: []string{"-created_at", "id"},
				want:         bson.D{{Key: "created_at", Value: -1}, {Key: "id", Value: 1}},
			},
			{
				name:         "appends_non_overlapping_aux_sort_and_dedups_existing",
				cursorFields: []string{"-created_at", "id"},
				auxSort:      MongoSort{{Key: "id", Value: -1}, {Key: "age", Value: 1}, {Key: "created_at", Value: 1}},
				want:         bson.D{{Key: "created_at", Value: -1}, {Key: "id", Value: 1}, {Key: "age", Value: 1}},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				b := NewMongoBuilder[MongoTestEntity](proxy).SetSort(tt.auxSort)
				b.SetCursorField(tt.cursorFields...)
				if got := b.buildCursorSort(); !reflect.DeepEqual(got, tt.want) {
					t.Fatalf("buildCursorSort() = %#v, want %#v", got, tt.want)
				}
			})
		}
	})

	t.Run("build_cursor_projection", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name         string
			fields       []string
			cursorFields []string
			wantKeys     []string
			wantNil      bool
		}{
			{
				name:         "empty_fields_returns_nil",
				fields:       nil,
				cursorFields: []string{"_id"},
				wantNil:      true,
			},
			{
				name:         "appends_missing_cursor_fields_without_duplicates",
				fields:       []string{"name", "created_at"},
				cursorFields: []string{"-created_at", "_id"},
				wantKeys:     []string{"name", "created_at", "_id"},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				b := NewMongoBuilder[MongoTestEntity](proxy)
				b.SetFields(tt.fields...).SetCursorField(tt.cursorFields...)
				got := b.buildCursorProjection()
				if tt.wantNil {
					if got != nil {
						t.Fatalf("expected nil projection, got %#v", got)
					}
					return
				}
				keys := make([]string, 0, len(got))
				for _, e := range got {
					if e.Value != 1 {
						t.Fatalf("expected projection value 1 for %q, got %v", e.Key, e.Value)
					}
					keys = append(keys, e.Key)
				}
				qbtest.AssertStringSliceEqual(t, keys, tt.wantKeys)
			})
		}
	})
}

func TestMongoBuilder_ExtractCursorValues(t *testing.T) {
	t.Parallel()

	oid := bson.NewObjectID()
	createdAt := bson.NewDateTimeFromTime(time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC))
	doc := bson.D{
		{Key: "_id", Value: oid},
		{Key: "meta", Value: bson.D{
			{Key: "created_at", Value: createdAt},
			{Key: "rank", Value: int32(42)},
		}},
	}
	wireBuf, err := bson.Marshal(doc)
	qbtest.AssertNoError(t, err)

	// 模拟 MongoDB 游标循环中深拷贝 cursor.Current，再覆盖底层 wire 缓冲区
	var lastRaw bson.Raw
	lastRaw = append(lastRaw[:0], wireBuf...)
	for i := range wireBuf {
		wireBuf[i] = 0xff
	}

	t.Run("nested_dotted_paths_and_copied_buffer", func(t *testing.T) {
		t.Parallel()
		fields := parseCursorSortFields([]string{"-meta.created_at", "meta.rank", "_id"})
		got, err := extractMongoCursorValues(lastRaw, fields)
		qbtest.AssertNoError(t, err)
		if !reflect.DeepEqual(got, []any{createdAt, int32(42), oid}) {
			t.Fatalf("expected [%v 42 %v], got %#v", createdAt, oid, got)
		}
	})

	t.Run("missing_top_level_or_nested_field_returns_error", func(t *testing.T) {
		t.Parallel()
		for _, field := range []string{"missing_top", "meta.missing_nested"} {
			t.Run(field, func(t *testing.T) {
				t.Parallel()
				_, err := extractMongoCursorValues(lastRaw, parseCursorSortFields([]string{field}))
				if err == nil {
					t.Fatalf("expected error for missing field %q, got nil", field)
				}
			})
		}
	})
}
