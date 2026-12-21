package builder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
)

type ElasticTestEntity struct {
	ID   uint32 `json:"id"`
	Name string `json:"name"`
	Age  int    `json:"age"`
}

func collectESPages(t *testing.T, b *ElasticSearchBuilder[ElasticTestEntity]) []uint32 {
	t.Helper()
	var all []uint32
	for range 10 {
		page, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		for _, it := range page.Items {
			all = append(all, it.ID)
		}
		if !page.HasMore {
			break
		}
		b.SetCursorValue(page.NextCursorValues...)
	}
	return all
}

func TestElasticSearchBuilder_Defaults(t *testing.T) {
	t.Parallel()
	b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{})), "test_index")
	meta := b.GetQueryMeta()
	if meta.DataSource != ElasticSearch || meta.Limit != defaultLimit || !meta.NeedPagination || !meta.NeedTotal {
		t.Fatalf("unexpected default meta: %+v", meta)
	}
}

func TestElasticSearchBuilder_Clone_Isolation(t *testing.T) {
	t.Parallel()

	orig := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{})), "orig_index").
		SetFilter(elastic.NewTermQuery("status", "active")).
		SetSort(elastic.NewFieldSort("id").Asc()).
		SetPitKeepAlive(2 * time.Minute).
		SetPITID("explicit-pit")
	orig.cursorPitID = "runtime-cursor-pit"

	cloned := orig.Clone()
	if cloned.index != "orig_index" || cloned.pitKeepAlive != 2*time.Minute || cloned.pitID != "explicit-pit" {
		t.Fatalf("expected cloned ES config preserved, got index=%q keepAlive=%v pitID=%q", cloned.index, cloned.pitKeepAlive, cloned.pitID)
	}
	// 运行态 cursorPitID 严禁被克隆，避免两个实例并发关闭同一 PIT
	if cloned.cursorPitID != "" {
		t.Fatalf("expected cloned cursorPitID to be empty, got %q", cloned.cursorPitID)
	}

	// 原地修改 cloned.sort 元素与 index，验证深拷贝隔离
	cloned.SetESIndex("cloned_index")
	cloned.sort[0] = elastic.NewFieldSort("age").Desc()
	if orig.index != "orig_index" {
		t.Fatalf("original index mutated: %q", orig.index)
	}
	origSrc, err := orig.sort[0].Source()
	qbtest.AssertNoError(t, err)
	rawOrig, _ := json.Marshal(origSrc)
	if !strings.Contains(string(rawOrig), `"id"`) {
		t.Fatalf("original sort slice mutated: %s", rawOrig)
	}
}

func TestElasticSearchBuilder_ValidationErrors(t *testing.T) {
	t.Parallel()

	esProxy := NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))

	t.Run("empty_index_rejected_across_entrypoints", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		b := NewElasticSearchBuilder[ElasticTestEntity](esProxy, "")
		b.SetFilter(elastic.NewMatchAllQuery())

		_, err := b.QueryList(ctx)
		qbtest.AssertErrorIs(t, err, ErrESIndexNotConfigured)

		_, err = b.QueryPageWithPIT(ctx)
		qbtest.AssertErrorIs(t, err, ErrESIndexNotConfigured)

		_, err = b.Explain(ctx)
		qbtest.AssertErrorIs(t, err, ErrESIndexNotConfigured)

		_, err = qbtest.CollectSeqErr(b.QueryCursor(ctx))
		qbtest.AssertErrorIs(t, err, ErrESIndexNotConfigured)
	})

	t.Run("query_page_with_pit_rejects_cursor_without_pit_id", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[ElasticTestEntity](esProxy, "test_index")
		b.SetCursorField("created_at", "id").
			SetCursorValue("2026-01-01T00:00:00Z", "doc_1").
			SetLimit(10)

		_, err := b.QueryPageWithPIT(t.Context())
		qbtest.AssertErrorIs(t, err, ErrPITCursorWithoutPITID)
	})

	t.Run("missing_adapter_rejected", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(), "test_index")
		_, err := b.QueryList(t.Context())
		qbtest.AssertErrorIs(t, err, ErrDataNotConfigured)
	})
}

func TestElasticSearchBuilder_PitKeepAliveString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		d    time.Duration
		want string
	}{
		{name: "zero_defaults_to_1m", d: 0, want: "1m"},
		{name: "negative_defaults_to_1m", d: -5 * time.Second, want: "1m"},
		{name: "whole_hours", d: 2 * time.Hour, want: "2h"},
		{name: "whole_minutes", d: 5 * time.Minute, want: "5m"},
		{name: "whole_seconds", d: 30 * time.Second, want: "30s"},
		{name: "milliseconds", d: 1500 * time.Millisecond, want: "1500ms"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(), "idx").SetPitKeepAlive(tt.d)
			if got := b.pitKeepAliveString(); got != tt.want {
				t.Fatalf("pitKeepAliveString(%v) = %q, want %q", tt.d, got, tt.want)
			}
		})
	}
}

func TestElasticSearchBuilder_QueryList(t *testing.T) {
	t.Parallel()

	t.Run("without_pagination_requests_max_result_window", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 25})
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
		b.SetStart(5).SetLimit(3).SetNeedPagination(false)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if len(result.Items) != 25 || result.Total != 25 {
			t.Fatalf("expected 25 items and total 25, got len=%d total=%d", len(result.Items), result.Total)
		}
		body := stub.LastSearch(t)
		if body["size"] != float64(esMaxResultWindow) {
			t.Fatalf("expected size=%d, got %v", esMaxResultWindow, body["size"])
		}
		if _, hasFrom := body["from"]; hasFrom {
			t.Fatalf("expected no from when pagination disabled, got %v", body["from"])
		}
	})

	t.Run("with_pagination_fields_sort_and_hooks", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 25})
		var beforeCalled, afterCalled bool

		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx").
			SetFilter(elastic.NewTermQuery("age", 25)).
			SetSort(elastic.NewFieldSort("id").Desc())
		b.SetStart(5).
			SetLimit(3).
			SetFields("id", "name").
			SetBeforeQueryHook(func(ctx context.Context) context.Context {
				beforeCalled = true
				return ctx
			}).
			SetAfterQueryHook(func(context.Context, core.Result[ElasticTestEntity], error) {
				afterCalled = true
			})

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if !beforeCalled || !afterCalled || len(result.Items) != 3 || result.Total != 25 {
			t.Fatalf("unexpected query result or hooks: before=%v after=%v len=%d total=%d", beforeCalled, afterCalled, len(result.Items), result.Total)
		}
		body := stub.LastSearch(t)
		if body["from"] != float64(5) || body["size"] != float64(3) {
			t.Fatalf("expected from=5 size=3, got from=%v size=%v", body["from"], body["size"])
		}
		if _, ok := body["_source"]; !ok {
			t.Fatalf("expected _source projection in search body, got %v", body)
		}
		if _, ok := body["sort"]; !ok {
			t.Fatalf("expected sort in search body, got %v", body)
		}
	})

	t.Run("need_total_false_skips_count", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 25})
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
		b.SetLimit(3).SetNeedTotal(false)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if result.Total != 0 || stub.CountCallCount() != 0 {
			t.Fatalf("expected total=0 and 0 count calls, got total=%d countCalls=%d", result.Total, stub.CountCallCount())
		}
	})

	t.Run("total_limit_uses_search_size_zero_and_track_total_hits", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 250})
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
		b.SetLimit(2).SetNeedTotal(true).SetTotalLimit(100)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if result.Total != 100 || stub.CountCallCount() != 0 {
			t.Fatalf("expected capped total=100 via /_search without /_count, got total=%d countCalls=%d", result.Total, stub.CountCallCount())
		}
		var sawTrackTotalHits bool
		for _, body := range stub.SearchBodies() {
			if body["size"] == float64(0) && body["track_total_hits"] == float64(100) {
				sawTrackTotalHits = true
			}
		}
		if !sawTrackTotalHits {
			t.Fatalf("expected /_search with size=0 and track_total_hits=100, got %v", stub.SearchBodies())
		}
	})

	t.Run("total_limit_handles_nil_total_hits", func(t *testing.T) {
		t.Parallel()
		_, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 10, NilTotalHits: true})
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
		b.SetLimit(2).SetNeedTotal(true).SetTotalLimit(50)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		if result.Total != 0 {
			t.Fatalf("expected total=0 when TotalHits is nil, got %d", result.Total)
		}
	})

	t.Run("propagates_search_count_and_decode_errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			cfg  qbtest.ESStubConfig
		}{
			{name: "search_http_500", cfg: qbtest.ESStubConfig{Total: 5, SearchStatus: http.StatusInternalServerError}},
			{name: "count_http_500", cfg: qbtest.ESStubConfig{Total: 5, CountStatus: http.StatusInternalServerError}},
			{name: "invalid_source_json", cfg: qbtest.ESStubConfig{Total: 5, InvalidSourceJSON: true}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, client := qbtest.NewESTestStub(t, tt.cfg)
				b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
				if _, err := b.QueryList(t.Context()); err == nil {
					t.Fatalf("expected error for %s, got nil", tt.name)
				}
			})
		}
	})
}

func TestElasticSearchBuilder_Explain(t *testing.T) {
	t.Parallel()
	proxy := NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))

	t.Run("list_without_pagination", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[ElasticTestEntity](proxy, "idx")
		b.SetStart(5).SetNeedPagination(false)

		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		if parsed["index"] != "idx" || parsed["size"] != float64(esMaxResultWindow) {
			t.Fatalf("unexpected explain output: %#v", parsed)
		}
		if _, ok := parsed["from"]; ok {
			t.Fatalf("expected no from when pagination disabled, got %#v", parsed["from"])
		}
	})

	t.Run("list_with_filter_sort_fields_and_pagination", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[ElasticTestEntity](proxy, "users").
			SetFilter(elastic.NewTermQuery("age", 30)).
			SetSort(elastic.NewFieldSort("id").Desc())
		b.SetFields("id", "name").SetStart(10).SetLimit(20)

		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		if parsed["index"] != "users" || parsed["from"] != float64(10) || parsed["size"] != float64(20) {
			t.Fatalf("unexpected header: %#v", parsed)
		}
		if len(parsed["_source"].([]any)) != 2 || len(parsed["sort"].([]any)) != 1 {
			t.Fatalf("expected _source and sort in explain, got %#v", parsed)
		}
	})

	t.Run("cursor_mode_mixed_directions_and_aux_sort", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[ElasticTestEntity](proxy, "users").
			SetFilter(elastic.NewTermQuery("age", 30)).
			SetSort(elastic.NewFieldSort("name").Asc())
		b.SetFields("id", "name").SetCursorField("-age", "id").SetLimit(25)

		dsl, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		var parsed map[string]any
		qbtest.AssertNoError(t, json.Unmarshal([]byte(dsl), &parsed))
		if parsed["mode"] != "cursor" || parsed["index"] != "users" || parsed["size"] != float64(25) {
			t.Fatalf("unexpected cursor explain header: %#v", parsed)
		}
		if len(parsed["_source"].([]any)) != 2 {
			t.Fatalf("expected _source in cursor explain, got %#v", parsed["_source"])
		}
		// 2 个游标字段 + 1 个辅助排序 = 3 个 sort 项
		if sortList, ok := parsed["sort"].([]any); !ok || len(sortList) != 3 {
			t.Fatalf("expected 3 sort entries, got %#v", parsed["sort"])
		}
	})

	t.Run("buildCursorSortSources_defaults_to_doc", func(t *testing.T) {
		t.Parallel()
		b := NewElasticSearchBuilder[ElasticTestEntity](proxy, "users")
		sortList, err := b.buildCursorSortSources()
		qbtest.AssertNoError(t, err)
		raw, _ := json.Marshal(sortList)
		if !strings.Contains(string(raw), `"_doc"`) {
			t.Fatalf("expected default _doc sort source, got %s", raw)
		}
	})
}

func TestElasticSearchBuilder_CursorHelpers(t *testing.T) {
	t.Parallel()

	t.Run("cleanupCursorQuery", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			result  *core.CursorPageResult[ElasticTestEntity]
			err     error
			wantPIT string
		}{
			{name: "keeps_pit_when_has_more", result: &core.CursorPageResult[ElasticTestEntity]{HasMore: true}, wantPIT: "pit-open"},
			{name: "closes_pit_when_no_more", result: &core.CursorPageResult[ElasticTestEntity]{HasMore: false}, wantPIT: ""},
			{name: "closes_pit_on_error", result: &core.CursorPageResult[ElasticTestEntity]{HasMore: true}, err: errors.New("boom"), wantPIT: ""},
			{name: "closes_pit_on_nil_result", result: nil, wantPIT: ""},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				es := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(), "idx")
				es.cursorPitID = "pit-open"
				es.cleanupCursorQuery(tt.result, tt.err)
				if es.cursorPitID != tt.wantPIT {
					t.Fatalf("cursorPitID = %q, want %q", es.cursorPitID, tt.wantPIT)
				}
			})
		}
	})

	t.Run("trimImplicitTiebreaker", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			values   []any
			keyCount int
			want     []any
		}{
			{name: "trims_single_tiebreaker", values: []any{float64(10), float64(7)}, keyCount: 1, want: []any{float64(10)}},
			{name: "trims_multi_field_tiebreaker", values: []any{"t", float64(7), float64(5)}, keyCount: 2, want: []any{"t", float64(7)}},
			{name: "same_length_unchanged", values: []any{"t", float64(7)}, keyCount: 2, want: []any{"t", float64(7)}},
			{name: "nil_preserved", values: nil, keyCount: 1, want: nil},
			{name: "zero_key_count_unchanged", values: []any{float64(1), float64(2)}, keyCount: 0, want: []any{float64(1), float64(2)}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				if got := trimImplicitTiebreaker(tt.values, tt.keyCount); !reflect.DeepEqual(got, tt.want) {
					t.Fatalf("expected %v, got %v", tt.want, got)
				}
			})
		}
	})

	t.Run("cursorSortKeyCount", func(t *testing.T) {
		t.Parallel()
		proxy := NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{}))
		tests := []struct {
			name         string
			cursorFields []string
			sorts        []elastic.Sorter
			want         int
		}{
			{name: "default_doc", want: 1},
			{name: "two_cursor_fields", cursorFields: []string{"created_at", "id"}, want: 2},
			{name: "explicit_shard_doc", cursorFields: []string{"id", "_shard_doc"}, want: 2},
			{name: "cursor_plus_aux_sort", cursorFields: []string{"id"}, sorts: []elastic.Sorter{elastic.NewFieldSort("age").Asc()}, want: 2},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				b := NewElasticSearchBuilder[ElasticTestEntity](proxy, "idx")
				if len(tt.sorts) > 0 {
					b.SetSort(tt.sorts...)
				}
				if len(tt.cursorFields) > 0 {
					b.SetCursorField(tt.cursorFields...)
				}
				if got := b.cursorSortKeyCount(); got != tt.want {
					t.Fatalf("cursorSortKeyCount() = %d, want %d", got, tt.want)
				}
			})
		}
	})

	t.Run("buildESCursorAfterQuery", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			fields []string
			values []any
			want   string
		}{
			{
				name:   "single_asc",
				fields: []string{"id"},
				values: []any{3},
				want:   `{"range":{"id":{"from":3,"include_lower":false,"include_upper":true,"to":null}}}`,
			},
			{
				name:   "mixed_multi_field",
				fields: []string{"-created_at", "id"},
				values: []any{"t", 7},
				want: `{"bool":{"minimum_should_match":"1","should":[` +
					`{"range":{"created_at":{"from":null,"include_lower":true,"include_upper":false,"to":"t"}}},` +
					`{"bool":{"filter":[{"term":{"created_at":"t"}},{"range":{"id":{"from":7,"include_lower":false,"include_upper":true,"to":null}}}]}}]}}`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				q, err := buildESCursorAfterQuery(parseCursorSortFields(tt.fields), tt.values)
				qbtest.AssertNoError(t, err)
				src, err := q.Source()
				qbtest.AssertNoError(t, err)
				got, _ := json.Marshal(src)
				if string(got) != tt.want {
					t.Fatalf("expected %s\n got %s", tt.want, got)
				}
			})
		}

		_, err := buildESCursorAfterQuery(parseCursorSortFields([]string{"_shard_doc"}), []any{1})
		qbtest.AssertErrorIs(t, err, ErrCursorMismatch)
	})

	t.Run("cursor_value_count_validation", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			auxSort []elastic.Sorter
			fields  []string
			values  []any
			wantErr bool
		}{
			{name: "no_aux_matching_cursor_count", fields: []string{"id"}, values: []any{1}},
			{name: "no_aux_extra_value_rejected", fields: []string{"id"}, values: []any{1, 2}, wantErr: true},
			{name: "aux_sort_cursor_field_count", auxSort: []elastic.Sorter{elastic.NewFieldSort("age")}, fields: []string{"id"}, values: []any{1}},
			{name: "aux_sort_full_sort_key_count", auxSort: []elastic.Sorter{elastic.NewFieldSort("age")}, fields: []string{"id"}, values: []any{1, 2}},
			{name: "aux_sort_exceeding_sort_key_count_rejected", auxSort: []elastic.Sorter{elastic.NewFieldSort("age")}, fields: []string{"id"}, values: []any{1, 2, 3}, wantErr: true},
			{name: "aux_sort_between_cursor_and_full_rejected", auxSort: []elastic.Sorter{elastic.NewFieldSort("age"), elastic.NewFieldSort("name")}, fields: []string{"id"}, values: []any{1, 2}, wantErr: true},
			{name: "pseudo_field_with_aux_sort_cursor_only_rejected", auxSort: []elastic.Sorter{elastic.NewFieldSort("age")}, fields: []string{"_shard_doc"}, values: []any{1}, wantErr: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5})
				b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
				if len(tt.auxSort) > 0 {
					b.SetSort(tt.auxSort...)
				}
				b.SetCursorField(tt.fields...).SetCursorValue(tt.values...).SetLimit(2)
				_, err := b.QueryPage(t.Context())
				if tt.wantErr {
					qbtest.AssertErrorIs(t, err, ErrCursorMismatch)
					return
				}
				qbtest.AssertNoError(t, err)
			})
		}
	})
}

func TestElasticSearchBuilder_CloseAndSetESIndexReleasePIT(t *testing.T) {
	t.Parallel()
	var _ io.Closer = (*ElasticSearchBuilder[ElasticTestEntity])(nil)

	// nil receiver Close 安全
	var nilES *ElasticSearchBuilder[ElasticTestEntity]
	qbtest.AssertNoError(t, nilES.Close())

	stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5})
	es := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx1")

	es.cursorPitID = "pit-open"
	qbtest.AssertNoError(t, es.Close())
	if es.cursorPitID != "" {
		t.Fatalf("expected Close to clear cursorPitID, got %q", es.cursorPitID)
	}
	// 幂等重复关闭不发请求
	qbtest.AssertNoError(t, es.Close())

	// 切换索引时释放旧索引 PIT
	es.cursorPitID = "pit-idx1"
	es.SetESIndex("idx2")
	if es.cursorPitID != "" {
		t.Fatalf("expected SetESIndex to clear stale cursorPitID, got %q", es.cursorPitID)
	}
	closed := stub.ClosedPITBodies()
	if len(closed) != 2 || !strings.Contains(closed[0], `"pit-open"`) || !strings.Contains(closed[1], `"pit-idx1"`) {
		t.Fatalf("expected two DELETE /_pit calls for pit-open and pit-idx1, got %v", closed)
	}
}

func TestElasticSearchBuilder_PITAndCursorRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("query_page_with_pit_cursor_fed_back", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5})
		data := NewDBProxyWithAdapters(NewElasticSearchAdapter(client))

		first := NewElasticSearchBuilder[ElasticTestEntity](data, "idx")
		first.SetCursorField("id").SetLimit(2)
		page1, err := first.QueryPageWithPIT(ctx)
		qbtest.AssertNoError(t, err)
		if !page1.HasMore || page1.PitID == "" || !reflect.DeepEqual(page1.NextCursorValues, []any{float64(2)}) {
			t.Fatalf("unexpected page1: %+v", page1)
		}

		var all []uint32
		for _, it := range page1.Items {
			all = append(all, it.ID)
		}
		pitID, cursor := page1.PitID, page1.NextCursorValues
		for range 5 {
			next := NewElasticSearchBuilder[ElasticTestEntity](data, "idx")
			next.SetCursorField("id").SetLimit(2)
			next.SetPITID(pitID).SetCursorValue(cursor...)
			page, err := next.QueryPageWithPIT(ctx)
			qbtest.AssertNoError(t, err)
			if got := stub.LastSearch(t)["search_after"]; !reflect.DeepEqual(got, cursor) {
				t.Fatalf("expected search_after %v, got %v", cursor, got)
			}
			for _, it := range page.Items {
				all = append(all, it.ID)
			}
			if !page.HasMore {
				break
			}
			pitID, cursor = page.PitID, page.NextCursorValues
		}
		if !slices.Equal(all, []uint32{1, 2, 3, 4, 5}) {
			t.Fatalf("expected ids [1 2 3 4 5], got %v", all)
		}
	})

	t.Run("query_page_same_builder_and_explicit_shard_doc", func(t *testing.T) {
		t.Parallel()
		_, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5})
		data := NewDBProxyWithAdapters(NewElasticSearchAdapter(client))

		b := NewElasticSearchBuilder[ElasticTestEntity](data, "idx")
		b.SetCursorField("id").SetLimit(2)
		if got := collectESPages(t, b); !slices.Equal(got, []uint32{1, 2, 3, 4, 5}) {
			t.Fatalf("expected ids [1 2 3 4 5], got %v", got)
		}

		bShard := NewElasticSearchBuilder[ElasticTestEntity](data, "idx")
		bShard.SetCursorField("id", "_shard_doc").SetLimit(2)
		page, err := bShard.QueryPageWithPIT(t.Context())
		qbtest.AssertNoError(t, err)
		if len(page.NextCursorValues) != 2 {
			t.Fatalf("expected explicit _shard_doc to keep 2 cursor values, got %v", page.NextCursorValues)
		}
	})

	t.Run("query_cursor_keeps_full_sort_values_internally", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5})
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
		b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)

		items, err := qbtest.CollectSeqErr(b.QueryCursor(t.Context()))
		qbtest.AssertNoError(t, err)
		var all []uint32
		for _, it := range items {
			all = append(all, it.ID)
		}
		if !slices.Equal(all, []uint32{1, 2, 3, 4, 5}) {
			t.Fatalf("expected ids [1 2 3 4 5], got %v", all)
		}
		searches := stub.SearchBodies()
		if len(searches) < 2 {
			t.Fatalf("expected multiple batches, got %d", len(searches))
		}
		if got := searches[1]["search_after"]; !reflect.DeepEqual(got, []any{float64(2), float64(1002)}) {
			t.Fatalf("expected full sort values with tiebreaker in internal search_after, got %v", got)
		}
	})

	t.Run("aux_sort_round_trip_and_cursor_only_filter", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5})
		data := NewDBProxyWithAdapters(NewElasticSearchAdapter(client))
		newB := func() *ElasticSearchBuilder[ElasticTestEntity] {
			b := NewElasticSearchBuilder[ElasticTestEntity](data, "idx").SetSort(elastic.NewFieldSort("age").Asc())
			b.SetCursorField("id").SetLimit(2)
			return b
		}

		page1, err := newB().QueryPageWithPIT(ctx)
		qbtest.AssertNoError(t, err)
		if !reflect.DeepEqual(page1.NextCursorValues, []any{float64(2), float64(2)}) {
			t.Fatalf("expected cursor + aux sort values [2 2], got %v", page1.NextCursorValues)
		}

		next := newB()
		next.SetPITID(page1.PitID).SetCursorValue(page1.NextCursorValues...)
		page2, err := next.QueryPageWithPIT(ctx)
		qbtest.AssertNoError(t, err)
		if !reflect.DeepEqual(stub.LastSearch(t)["search_after"], []any{float64(2), float64(2)}) || len(page2.Items) != 2 || page2.Items[0].ID != 3 {
			t.Fatalf("unexpected page2: items=%+v search_after=%v", page2.Items, stub.LastSearch(t)["search_after"])
		}

		if got := collectESPages(t, newB()); !slices.Equal(got, []uint32{1, 2, 3, 4, 5}) {
			t.Fatalf("expected same-builder aux sort pages [1 2 3 4 5], got %v", got)
		}

		// 仅提供游标字段值（或 SetStart）且存在辅助排序时转为 range 过滤而非 search_after
		bFilter := NewElasticSearchBuilder[ElasticTestEntity](data, "idx").SetSort(elastic.NewFieldSort("age").Desc())
		bFilter.SetCursorField("id").SetCursorValue(3).SetLimit(2)
		_, err = bFilter.QueryPage(ctx)
		qbtest.AssertNoError(t, err)
		body := stub.LastSearch(t)
		if _, ok := body["search_after"]; ok {
			t.Fatalf("expected no search_after, got %v", body["search_after"])
		}
		queryJSON, _ := json.Marshal(body["query"])
		for _, fragment := range []string{`"must":{"match_all":{}}`, `"range":{"id":{"from":3,"include_lower":false`} {
			if !strings.Contains(string(queryJSON), fragment) {
				t.Fatalf("expected query %s to contain %s", queryJSON, fragment)
			}
		}

		bStart := NewElasticSearchBuilder[ElasticTestEntity](data, "idx").SetSort(elastic.NewFieldSort("age").Desc())
		bStart.SetCursorField("id").SetStart(4).SetLimit(2)
		_, err = bStart.QueryPage(ctx)
		qbtest.AssertNoError(t, err)
		if _, ok := stub.LastSearch(t)["search_after"]; ok {
			t.Fatal("expected start-as-cursor with aux sort to use filter instead of search_after")
		}
	})

	t.Run("rolls_back_opened_pit_on_search_error_and_handles_open_pit_error", func(t *testing.T) {
		t.Parallel()
		stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5, SearchStatus: http.StatusInternalServerError})
		b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "idx")
		b.SetCursorField("id").SetLimit(2)

		if _, err := b.QueryPage(t.Context()); err == nil {
			t.Fatal("expected search error, got nil")
		}
		if stub.OpenPITCount() != 1 || stub.ClosePITCount() != 1 || b.cursorPitID != "" {
			t.Fatalf("expected opened PIT rolled back on search failure, got open=%d close=%d pit=%q", stub.OpenPITCount(), stub.ClosePITCount(), b.cursorPitID)
		}

		_, openErrClient := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 5, OpenPITStatus: http.StatusInternalServerError})
		bOpenErr := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(openErrClient)), "idx")
		bOpenErr.SetCursorField("id").SetLimit(2)
		if _, err := bOpenErr.QueryPage(t.Context()); err == nil {
			t.Fatal("expected OpenPointInTime error, got nil")
		}
	})
}

func TestElasticSearchBuilder_CursorAndOpenCursorPITLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("query_cursor_uniterated_break_and_pull2_stop", func(t *testing.T) {
		t.Parallel()

		t.Run("uniterated_opens_no_pit", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 4})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)
			_ = b.QueryCursor(t.Context())
			if stub.OpenPITCount() != 0 || stub.ClosePITCount() != 0 {
				t.Fatalf("expected 0 open/close PIT, got open=%d close=%d", stub.OpenPITCount(), stub.ClosePITCount())
			}
		})

		t.Run("item_break_closes_pit", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 4})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)
			for item, err := range b.QueryCursor(t.Context()) {
				qbtest.AssertNoError(t, err)
				if item.ID != 1 {
					t.Fatalf("expected first item ID 1, got %d", item.ID)
				}
				break
			}
			if stub.OpenPITCount() != 1 || stub.ClosePITCount() != 1 || b.cursorPitID != "" || b.GetQueryMeta().IsCursorQuery {
				t.Fatalf("expected PIT closed and meta reset on break, open=%d close=%d pit=%q", stub.OpenPITCount(), stub.ClosePITCount(), b.cursorPitID)
			}
		})

		t.Run("iter_pull2_stop_closes_pit", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 4})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)

			next, stop := iter.Pull2(b.QueryCursor(t.Context()))
			defer stop()
			item, err, ok := next()
			if !ok || err != nil || item == nil || item.ID != 1 {
				t.Fatalf("expected first item ID 1, got item=%v err=%v ok=%v", item, err, ok)
			}
			stop()
			if stub.OpenPITCount() != 1 || stub.ClosePITCount() != 1 || b.cursorPitID != "" {
				t.Fatalf("expected iter.Pull2 stop() to close PIT, open=%d close=%d pit=%q", stub.OpenPITCount(), stub.ClosePITCount(), b.cursorPitID)
			}
		})
	})

	t.Run("open_cursor_pit_lifecycle", func(t *testing.T) {
		t.Parallel()

		t.Run("close_before_next_opens_no_pit", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 3})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)

			cur, err := b.OpenCursor(t.Context())
			qbtest.AssertNoError(t, err)
			qbtest.AssertNoError(t, cur.Close())
			if stub.OpenPITCount() != 0 || stub.ClosePITCount() != 0 {
				t.Fatalf("expected 0 open/close PIT, got open=%d close=%d", stub.OpenPITCount(), stub.ClosePITCount())
			}
		})

		t.Run("early_close_releases_pit", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 3})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)

			cur, err := b.OpenCursor(t.Context())
			qbtest.AssertNoError(t, err)
			if !cur.Next() || cur.Item().ID != 1 {
				t.Fatalf("expected first item ID 1, got %v", cur.Item())
			}
			qbtest.AssertNoError(t, cur.Close())
			if stub.OpenPITCount() != 1 || stub.ClosePITCount() != 1 || b.cursorPitID != "" || b.GetQueryMeta().IsCursorQuery {
				t.Fatalf("expected PIT closed and meta reset, open=%d close=%d pit=%q", stub.OpenPITCount(), stub.ClosePITCount(), b.cursorPitID)
			}
		})

		t.Run("full_iteration_auto_releases_pit_and_close_reports_error_once", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 3, ClosePITStatus: http.StatusInternalServerError})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)

			cur, err := b.OpenCursor(t.Context())
			qbtest.AssertNoError(t, err)
			var ids []uint32
			for cur.Next() {
				ids = append(ids, cur.Item().ID)
			}
			qbtest.AssertNoError(t, cur.Err())
			if !slices.Equal(ids, []uint32{1, 2, 3}) {
				t.Fatalf("expected [1 2 3], got %v", ids)
			}
			if stub.OpenPITCount() != 1 || stub.ClosePITCount() != 1 || b.cursorPitID != "" {
				t.Fatalf("expected auto-close PIT at EOF, open=%d close=%d pit=%q", stub.OpenPITCount(), stub.ClosePITCount(), b.cursorPitID)
			}
			if err := cur.Close(); err == nil {
				t.Fatal("expected Close() to surface PIT close error")
			}
			if stub.ClosePITCount() != 1 {
				t.Fatalf("expected Close() not to call DELETE /_pit twice, got %d", stub.ClosePITCount())
			}
			qbtest.AssertNoError(t, cur.Close())
		})

		t.Run("default_shard_doc_with_need_pagination_enables_pit", func(t *testing.T) {
			t.Parallel()
			stub, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 2, StrictShardDocPIT: true})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			b.SetLimit(2)

			cur, err := b.OpenCursor(t.Context())
			qbtest.AssertNoError(t, err)
			defer func() { _ = cur.Close() }()

			var ids []uint32
			for cur.Next() {
				ids = append(ids, cur.Item().ID)
			}
			qbtest.AssertNoError(t, cur.Err())
			if !slices.Equal(ids, []uint32{1, 2}) {
				t.Fatalf("expected [1 2], got %v", ids)
			}
			// 在主测试 goroutine 断言自动注入的 _shard_doc 排序与 PIT 上下文
			searchJSON, _ := json.Marshal(stub.LastSearch(t))
			if !strings.Contains(string(searchJSON), `"_shard_doc"`) || !strings.Contains(string(searchJSON), `"pit"`) {
				t.Fatalf("expected auto _shard_doc sort inside PIT search, got %s", searchJSON)
			}
			if stub.OpenPITCount() != 1 || stub.SearchCallCount() != 1 || stub.ClosePITCount() != 1 || b.cursorPitID != "" {
				t.Fatalf("expected open=1 search=1 close=1 pit='', got open=%d search=%d close=%d pit=%q", stub.OpenPITCount(), stub.SearchCallCount(), stub.ClosePITCount(), b.cursorPitID)
			}
		})

		t.Run("active_cursor_rejects_query_page_with_pit", func(t *testing.T) {
			t.Parallel()
			_, client := qbtest.NewESTestStub(t, qbtest.ESStubConfig{Total: 2})
			b := NewElasticSearchBuilder[ElasticTestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(client)), "users")
			cur, err := b.OpenCursor(t.Context())
			qbtest.AssertNoError(t, err)
			defer func() { qbtest.AssertNoError(t, cur.Close()) }()

			res, err := b.QueryPageWithPIT(t.Context())
			if res != nil {
				t.Fatalf("expected nil result, got %v", res)
			}
			qbtest.AssertErrorIs(t, err, ErrCursorAlreadyActive)
		})
	})
}
