package builder

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"gorm.io/gorm"
)

// CursorTestEntity 游标查询测试实体
type CursorTestEntity struct {
	ID        uint32 `json:"id" gorm:"column:id"`
	Name      string `json:"name" gorm:"column:name"`
	CreatedAt int64  `json:"created_at" bson:"created_at" gorm:"column:created_at"`
}

// newShortCircuitPagesGormBuilder 构造按批次返回预置分页数据的短路 GormBuilder
func newShortCircuitPagesGormBuilder[R any](
	data *core.DBProxy,
	pages []core.CursorPageResult[R],
) *GormBuilder[R] {
	var idx int
	b := NewGormBuilder[R](data)
	b.Use(func(
		ctx context.Context,
		q Querier[R],
		next func(context.Context) (core.Result[R], error),
	) (core.Result[R], error) {
		if idx >= len(pages) {
			return &core.CursorPageResult[R]{}, nil
		}
		p := pages[idx]
		idx++
		return &p, nil
	})
	return b
}

func newTestCursor[R any](
	ctx context.Context,
	batchSize int,
	initialCursorValues []any,
	singleBatch bool,
	needTotal bool,
	fetchBatch cursorFetchBatch[R],
) *Cursor[R] {
	var flags cursorFlags
	if singleBatch {
		flags.set(cursorFlagSingleBatch)
	}
	if needTotal {
		flags.set(cursorFlagNeedTotal)
	}
	return &Cursor[R]{
		ctx:              ctx,
		batchSize:        batchSize,
		flags:            flags,
		nextCursor:       initialCursorValues,
		lastCursorValues: initialCursorValues,
		idx:              -1,
		fetchBatch:       fetchBatch,
	}
}

func TestParseCursorSortFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		input       []string
		wantFields  []cursorSortField
		wantAsc     bool
		wantUniform bool
	}{
		{
			name:        "empty",
			input:       nil,
			wantFields:  []cursorSortField{},
			wantAsc:     true,
			wantUniform: false,
		},
		{
			name:  "all_asc",
			input: []string{"created_at", "+id"},
			wantFields: []cursorSortField{
				{Field: "created_at", Asc: true},
				{Field: "id", Asc: true},
			},
			wantAsc:     true,
			wantUniform: true,
		},
		{
			name:  "all_desc",
			input: []string{"-created_at", "-id"},
			wantFields: []cursorSortField{
				{Field: "created_at", Asc: false},
				{Field: "id", Asc: false},
			},
			wantAsc:     false,
			wantUniform: true,
		},
		{
			name:  "mixed_directions",
			input: []string{"-created_at", "id", "+score"},
			wantFields: []cursorSortField{
				{Field: "created_at", Asc: false},
				{Field: "id", Asc: true},
				{Field: "score", Asc: true},
			},
			wantAsc:     false,
			wantUniform: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := parseCursorSortFields(tt.input)
			if !reflect.DeepEqual(got, tt.wantFields) {
				t.Fatalf("parseCursorSortFields(%v) = %+v, want %+v", tt.input, got, tt.wantFields)
			}
			asc, uniform := isUniformCursorDirection(got)
			if uniform != tt.wantUniform || (uniform && asc != tt.wantAsc) {
				t.Fatalf("isUniformCursorDirection = (asc=%v, uniform=%v), want (asc=%v, uniform=%v)", asc, uniform, tt.wantAsc, tt.wantUniform)
			}
		})
	}
}

func TestResolveInitialCursorValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		cursorValues []any
		start        uint32
		want         []any
	}{
		{name: "cursor_values_take_priority_over_start", cursorValues: []any{uint32(50)}, start: 100, want: []any{uint32(50)}},
		{name: "start_fallback_when_cursor_values_empty", cursorValues: nil, start: 100, want: []any{uint32(100)}},
		{name: "neither_set_returns_nil", cursorValues: nil, start: 0, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveInitialCursorValues(tt.cursorValues, tt.start)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("resolveInitialCursorValues(%v, %d) = %v, want %v", tt.cursorValues, tt.start, got, tt.want)
			}
		})
	}
}

func TestCursor_IterationAndStateMachine(t *testing.T) {
	t.Parallel()

	t.Run("normal_multi_batch_iteration", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		cur := newTestCursor[CursorTestEntity](t.Context(), 2, nil, false, false,
			func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				callCount++
				switch callCount {
				case 1:
					if cursorValues != nil {
						t.Errorf("first batch cursorValues = %v, want nil", cursorValues)
					}
					return []*CursorTestEntity{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}}, []any{uint32(2)}, 0, false, nil
				case 2:
					if !reflect.DeepEqual(cursorValues, []any{uint32(2)}) {
						t.Errorf("second batch cursorValues = %v, want [2]", cursorValues)
					}
					return []*CursorTestEntity{{ID: 3, Name: "Charlie"}}, []any{uint32(3)}, 0, false, nil
				default:
					t.Fatalf("unexpected batch call %d", callCount)
					return nil, nil, 0, false, nil
				}
			},
		)
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(ids, []uint32{1, 2, 3}) {
			t.Fatalf("expected IDs [1 2 3], got %v", ids)
		}
		if callCount != 2 {
			t.Fatalf("expected 2 batch calls, got %d", callCount)
		}
	})

	t.Run("empty_first_batch", func(t *testing.T) {
		t.Parallel()
		cur := newTestCursor[CursorTestEntity](t.Context(), 10, nil, false, false,
			func(context.Context, []any, bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				return []*CursorTestEntity{}, nil, 0, false, nil
			},
		)
		defer func() { _ = cur.Close() }()

		if cur.Next() {
			t.Fatal("expected Next()=false on empty first batch")
		}
		qbtest.AssertNoError(t, cur.Err())
	})

	t.Run("fetch_error_preserved_after_close", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("database connection failed")
		cur := newTestCursor[CursorTestEntity](t.Context(), 10, nil, false, false,
			func(context.Context, []any, bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				return nil, nil, 0, false, wantErr
			},
		)
		if cur.Next() {
			t.Fatal("expected Next()=false on fetch error")
		}
		qbtest.AssertNoError(t, cur.Close())
		qbtest.AssertErrorIs(t, cur.Err(), wantErr)
	})

	t.Run("break_early_does_not_fetch_next_batch", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		cur := newTestCursor[CursorTestEntity](t.Context(), 10, nil, false, false,
			func(context.Context, []any, bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				callCount++
				items := make([]*CursorTestEntity, 10)
				for i := range items {
					items[i] = &CursorTestEntity{ID: uint32(callCount*10 + i + 1)}
				}
				return items, []any{items[len(items)-1].ID}, 0, false, nil
			},
		)
		defer func() { _ = cur.Close() }()

		var count int
		for cur.Next() {
			count++
			if count >= 3 {
				break
			}
		}
		qbtest.AssertNoError(t, cur.Err())
		if count != 3 || callCount != 1 {
			t.Fatalf("expected 3 items in 1 fetch, got count=%d calls=%d", count, callCount)
		}
	})

	t.Run("with_initial_cursor_values", func(t *testing.T) {
		t.Parallel()
		var seenCursors [][]any
		callCount := 0
		cur := newTestCursor[CursorTestEntity](t.Context(), 2, []any{uint32(10)}, false, false,
			func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				callCount++
				seenCursors = append(seenCursors, append([]any(nil), cursorValues...))
				if callCount == 1 {
					return []*CursorTestEntity{{ID: 11}, {ID: 12}}, []any{uint32(12)}, 0, false, nil
				}
				return []*CursorTestEntity{{ID: 13}}, []any{uint32(13)}, 0, false, nil
			},
		)
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(ids, []uint32{11, 12, 13}) {
			t.Fatalf("expected IDs [11 12 13], got %v", ids)
		}
		if len(seenCursors) != 2 || !reflect.DeepEqual(seenCursors[0], []any{uint32(10)}) || !reflect.DeepEqual(seenCursors[1], []any{uint32(12)}) {
			t.Fatalf("unexpected cursor progression: %v", seenCursors)
		}
	})

	t.Run("need_total_false_reports_batch_len", func(t *testing.T) {
		t.Parallel()
		cur := newTestCursor[CursorTestEntity](t.Context(), 10, nil, false, false,
			func(context.Context, []any, bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				return []*CursorTestEntity{{ID: 1}}, nil, 50, false, nil
			},
		)
		defer func() { _ = cur.Close() }()

		var count int
		for cur.Next() {
			count++
		}
		qbtest.AssertNoError(t, cur.Err())
		if count != 1 || cur.Total() != 1 {
			t.Fatalf("expected count=1 total=1, got count=%d total=%d", count, cur.Total())
		}
	})

	t.Run("is_first_batch_flag_and_first_batch_total_preserved", func(t *testing.T) {
		t.Parallel()
		var firstBatchFlags []bool
		callCount := 0
		cur := newTestCursor[CursorTestEntity](t.Context(), 1, nil, false, true,
			func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				callCount++
				firstBatchFlags = append(firstBatchFlags, isFirstBatch)
				switch callCount {
				case 1:
					return []*CursorTestEntity{{ID: 1}}, []any{uint32(1)}, 42, false, nil
				case 2, 3:
					// 后续批次返回不同 total（999），验证不会覆写首批次记录的 42
					return []*CursorTestEntity{{ID: uint32(callCount)}}, []any{uint32(callCount)}, 999, false, nil
				default:
					return nil, nil, 0, false, nil
				}
			},
		)
		defer func() { _ = cur.Close() }()

		for cur.Next() {
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(firstBatchFlags, []bool{true, false, false, false}) {
			t.Fatalf("expected isFirstBatch [true false false false], got %v", firstBatchFlags)
		}
		if cur.Total() != 42 {
			t.Fatalf("expected Total()=42 from first batch, got %d", cur.Total())
		}
	})

	t.Run("preserves_last_cursor_values_when_trailing_batch_has_no_cursor", func(t *testing.T) {
		t.Parallel()
		call := 0
		cur := newTestCursor[CursorTestEntity](t.Context(), 2, []any{uint32(10)}, false, false,
			func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
				call++
				if call == 1 {
					return []*CursorTestEntity{{ID: 11}, {ID: 12}}, []any{uint32(12)}, 0, true, nil
				}
				return []*CursorTestEntity{{ID: 13}}, nil, 0, false, nil
			},
		)
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(ids, []uint32{11, 12, 13}) {
			t.Fatalf("expected [11 12 13], got %v", ids)
		}
		if got := cur.CursorValues(); !reflect.DeepEqual(got, []any{uint32(12)}) {
			t.Fatalf("expected preserved CursorValues [12], got %v", got)
		}
	})

	t.Run("empty_non_nil_next_cursor_returns_error", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"Next", "NextBatch"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				calls := 0
				cur := newTestCursor[CursorTestEntity](t.Context(), 2, nil, false, false,
					func(context.Context, []any, bool) ([]*CursorTestEntity, []any, int64, bool, error) {
						calls++
						if calls > 1 {
							t.Fatal("should not issue second batch when nextCursorValues is empty")
						}
						return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{}, 0, false, nil
					},
				)
				defer func() { _ = cur.Close() }()

				var gotItems int
				if mode == "Next" {
					for cur.Next() {
						gotItems++
					}
				} else {
					for cur.NextBatch() {
						gotItems += len(cur.Batch())
					}
				}
				if gotItems != 2 {
					t.Fatalf("expected 2 items before error, got %d", gotItems)
				}
				qbtest.AssertErrorIs(t, cur.Err(), ErrFetchBatchCursorMissing)
			})
		}
	})
}

func TestCursor_NilAndZeroValueSafe(t *testing.T) {
	t.Parallel()

	assertSafe := func(t *testing.T, label string, c *Cursor[CursorTestEntity]) {
		t.Helper()
		if c.Next() {
			t.Errorf("%s: Next() should return false", label)
		}
		if c.NextBatch() {
			t.Errorf("%s: NextBatch() should return false", label)
		}
		if c.Item() != nil {
			t.Errorf("%s: Item() should be nil", label)
		}
		if c.Batch() != nil {
			t.Errorf("%s: Batch() should be nil", label)
		}
		if c.Total() != 0 {
			t.Errorf("%s: Total() should be 0", label)
		}
		if c.CursorValues() != nil {
			t.Errorf("%s: CursorValues() should be nil", label)
		}
		if c.Err() != nil {
			t.Errorf("%s: Err() should be nil", label)
		}
		if c.Close() != nil {
			t.Errorf("%s: Close() should be nil", label)
		}
	}

	var nilCur *Cursor[CursorTestEntity]
	assertSafe(t, "nil Cursor", nilCur)

	var zeroCur Cursor[CursorTestEntity]
	assertSafe(t, "zero Cursor", &zeroCur)
}

func TestOpenCursor_ItemIterationMetadataAndLifecycle(t *testing.T) {
	t.Parallel()

	var beforeCalls, afterCalls int
	var seenCursors [][]any
	var hookHasMore []bool

	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
	b := NewGormBuilder[CursorTestEntity](data)
	b.SetLimit(2).
		SetNeedPagination(false).
		SetNeedTotal(true).
		SetBeforeQueryHook(func(ctx context.Context) context.Context {
			beforeCalls++
			return ctx
		}).
		SetAfterQueryHook(func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
			qbtest.AssertNoError(t, err)
			afterCalls++
			hookHasMore = append(hookHasMore, result.GetHasMore())
		}).
		Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
			meta := q.GetQueryMeta()
			if !meta.IsCursorQuery || meta.IsPageQuery {
				t.Fatalf("unexpected query mode during OpenCursor iteration: %+v", meta)
			}
			qbtest.AssertStringSliceEqual(t, meta.CursorFields, []string{"id"})
			seenCursors = append(seenCursors, append([]any(nil), meta.CursorValues...))
			if len(meta.CursorValues) == 0 {
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1, Name: "A"}, {ID: 2, Name: "B"}},
					Total:            3,
					HasMore:          true,
					NextCursorValues: []any{uint32(2)},
				}, nil
			}
			return &core.CursorPageResult[CursorTestEntity]{
				Items:            []*CursorTestEntity{{ID: 3, Name: "C"}},
				Total:            0,
				HasMore:          false,
				NextCursorValues: []any{uint32(3)},
			}, nil
		})

	cur, err := b.OpenCursor(t.Context())
	qbtest.AssertNoError(t, err)
	defer func() { qbtest.AssertNoError(t, cur.Close()) }()

	// 打开后尚未拉取首批次：BeforeQueryHook 已执行一次，尚未触发后端查询与 AfterQueryHook
	if beforeCalls != 1 || afterCalls != 0 || len(seenCursors) != 0 {
		t.Fatalf("unexpected eager state after OpenCursor: before=%d after=%d fetches=%d", beforeCalls, afterCalls, len(seenCursors))
	}
	if cur.Item() != nil || cur.Batch() != nil || cur.Total() != 0 || cur.CursorValues() != nil {
		t.Fatalf("expected zero position before first Next, got item=%v batch=%v total=%d cv=%v", cur.Item(), cur.Batch(), cur.Total(), cur.CursorValues())
	}

	var ids []uint32
	for cur.Next() {
		item := cur.Item()
		if item == nil {
			t.Fatal("expected non-nil Item() while Next() is true")
		}
		if cur.Batch() != nil {
			t.Fatal("expected Batch() to be nil when positioned by Next()")
		}
		if cur.Total() != 3 {
			t.Fatalf("expected Total()=3 across all batches, got %d", cur.Total())
		}
		cv := cur.CursorValues()
		if len(cv) == 0 {
			t.Fatal("expected non-empty CursorValues()")
		}
		cv[0] = uint32(999)
		ids = append(ids, item.ID)
	}
	qbtest.AssertNoError(t, cur.Err())
	if !slices.Equal(ids, []uint32{1, 2, 3}) {
		t.Fatalf("expected ids [1 2 3], got %v", ids)
	}
	if cur.Item() != nil || cur.Batch() != nil || cur.Total() != 3 {
		t.Fatalf("unexpected EOF cursor state: item=%v batch=%v total=%d", cur.Item(), cur.Batch(), cur.Total())
	}
	if got := cur.CursorValues(); !reflect.DeepEqual(got, []any{uint32(3)}) {
		t.Fatalf("expected high-water mark CursorValues=[3] after EOF, got %v", got)
	}
	if meta := b.GetQueryMeta(); meta.IsCursorQuery || len(meta.CursorFields) != 0 || meta.CursorValues != nil {
		t.Fatalf("expected builder meta restored immediately at EOF, got %+v", meta)
	}
	if afterCalls != 2 || !slices.Equal(hookHasMore, []bool{true, false}) {
		t.Fatalf("expected 2 AfterQueryHook calls with HasMore [true false], got calls=%d hasMore=%v", afterCalls, hookHasMore)
	}
	if len(seenCursors) != 2 || len(seenCursors[1]) != 1 || seenCursors[1][0] != uint32(2) {
		t.Fatalf("expected cursor progression [[] [2]], got %v", seenCursors)
	}

	if cur.Next() || cur.NextBatch() {
		t.Fatal("expected Next/NextBatch to return false after EOF")
	}
	if len(seenCursors) != 2 {
		t.Fatalf("expected no extra fetches after EOF, got %d", len(seenCursors))
	}
	qbtest.AssertNoError(t, cur.Close())
	qbtest.AssertNoError(t, cur.Close())
}

func TestOpenCursor_BatchIterationAndMixedNextModes(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	newTwoBatchBuilder := func(t *testing.T) *GormBuilder[CursorTestEntity] {
		t.Helper()
		b := newShortCircuitPagesGormBuilder(data, []core.CursorPageResult[CursorTestEntity]{
			{Items: []*CursorTestEntity{{ID: 1}, {ID: 2}, {ID: 3}}, Total: 5, NextCursorValues: []any{uint32(3)}},
			{Items: []*CursorTestEntity{{ID: 4}, {ID: 5}}, Total: 0, NextCursorValues: []any{uint32(5)}},
		})
		b.SetCursorField("id").SetLimit(3).SetNeedPagination(false).SetNeedTotal(true)
		return b
	}

	t.Run("pure_NextBatch", func(t *testing.T) {
		t.Parallel()
		cur, err := newTwoBatchBuilder(t).OpenCursor(t.Context())
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		var batchLens []int
		var checkpoints []any
		for cur.NextBatch() {
			if cur.Item() != nil {
				t.Fatal("expected Item() to be nil when positioned by NextBatch()")
			}
			batchLens = append(batchLens, len(cur.Batch()))
			checkpoints = append(checkpoints, cur.CursorValues()[0])
			if cur.Total() != 5 {
				t.Fatalf("expected Total=5, got %d", cur.Total())
			}
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(batchLens, []int{3, 2}) {
			t.Fatalf("expected batch sizes [3 2], got %v", batchLens)
		}
		if !reflect.DeepEqual(checkpoints, []any{uint32(3), uint32(5)}) {
			t.Fatalf("expected checkpoints [3 5], got %v", checkpoints)
		}
	})

	t.Run("mixed_Next_then_NextBatch_then_Next_loses_no_items", func(t *testing.T) {
		t.Parallel()
		cur, err := newTwoBatchBuilder(t).OpenCursor(t.Context())
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		var got []uint32
		if !cur.Next() || cur.Item().ID != 1 {
			t.Fatalf("expected first Next() ID=1, got %v", cur.Item())
		}
		got = append(got, cur.Item().ID)

		if !cur.NextBatch() {
			t.Fatal("expected NextBatch() to yield remaining tail of batch 1")
		}
		for _, item := range cur.Batch() {
			got = append(got, item.ID)
		}
		if !slices.Equal(got, []uint32{1, 2, 3}) {
			t.Fatalf("expected [1 2 3] after draining batch 1 tail, got %v", got)
		}

		for cur.Next() {
			got = append(got, cur.Item().ID)
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(got, []uint32{1, 2, 3, 4, 5}) {
			t.Fatalf("expected complete [1 2 3 4 5], got %v", got)
		}
	})

	t.Run("singleBatch_mode_stops_after_first_batch_and_preserves_total", func(t *testing.T) {
		t.Parallel()
		var fetches int
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").
			SetLimit(2).
			SetNeedPagination(true).
			SetNeedTotal(true).
			Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				fetches++
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}},
					Total:            50,
					NextCursorValues: []any{uint32(2)},
				}, nil
			})

		cur, err := b.OpenCursor(t.Context())
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		var count int
		for cur.Next() {
			count++
		}
		qbtest.AssertNoError(t, cur.Err())
		if count != 2 || fetches != 1 || cur.Total() != 50 {
			t.Fatalf("expected 2 items in 1 fetch with total=50, got count=%d fetches=%d total=%d", count, fetches, cur.Total())
		}
	})
}

func TestOpenCursor_TwoCursorLockstepMergeJoin(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	makeCursor := func(t *testing.T, pages [][]*CursorTestEntity) *Cursor[CursorTestEntity] {
		t.Helper()
		pageResults := make([]core.CursorPageResult[CursorTestEntity], len(pages))
		for i, items := range pages {
			var nextCV []any
			if len(items) > 0 {
				nextCV = []any{items[len(items)-1].ID}
			}
			pageResults[i] = core.CursorPageResult[CursorTestEntity]{Items: items, NextCursorValues: nextCV}
		}
		b := newShortCircuitPagesGormBuilder(data, pageResults)
		b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)
		cur, err := b.OpenCursor(t.Context())
		qbtest.AssertNoError(t, err)
		return cur
	}

	curA := makeCursor(t, [][]*CursorTestEntity{{{ID: 1}, {ID: 3}}, {{ID: 5}}})
	defer func() { _ = curA.Close() }()

	curB := makeCursor(t, [][]*CursorTestEntity{{{ID: 2}, {ID: 3}}, {{ID: 4}, {ID: 5}}})
	defer func() { _ = curB.Close() }()

	var common []uint32
	hasA, hasB := curA.Next(), curB.Next()
	for hasA && hasB {
		idA, idB := curA.Item().ID, curB.Item().ID
		switch {
		case idA == idB:
			common = append(common, idA)
			hasA, hasB = curA.Next(), curB.Next()
		case idA < idB:
			hasA = curA.Next()
		default:
			hasB = curB.Next()
		}
	}
	qbtest.AssertNoError(t, errors.Join(curA.Err(), curB.Err()))
	if !slices.Equal(common, []uint32{3, 5}) {
		t.Fatalf("expected intersection [3 5], got %v", common)
	}
}

func TestOpenCursor_ValidationEmptyAndCancellation(t *testing.T) {
	t.Parallel()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	t.Run("validation_failure_cleans_builder_state", func(t *testing.T) {
		t.Parallel()
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorValue(uint32(1), uint32(2))

		cur, err := b.OpenCursor(t.Context())
		if cur != nil {
			t.Fatalf("expected nil cursor, got %v", cur)
		}
		qbtest.AssertErrorIs(t, err, ErrCursorMismatch)
		if meta := b.GetQueryMeta(); meta.IsCursorQuery || len(meta.CursorFields) != 0 {
			t.Fatalf("validation failure must not leave dirty cursor state: %+v", meta)
		}
	})

	t.Run("before_hook_panic_cleans_builder_state", func(t *testing.T) {
		t.Parallel()
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetBeforeQueryHook(func(ctx context.Context) context.Context {
			panic("before boom")
		})

		var caught any
		func() {
			defer func() { caught = recover() }()
			_, _ = b.OpenCursor(t.Context())
		}()
		if caught != "before boom" {
			t.Fatalf("expected panic before boom, got %v", caught)
		}
		if meta := b.GetQueryMeta(); meta.IsCursorQuery || len(meta.CursorFields) != 0 {
			t.Fatalf("beforeHook panic must not leave dirty cursor state: %+v", meta)
		}
	})

	t.Run("close_without_next_skips_after_hook_and_fetches", func(t *testing.T) {
		t.Parallel()
		var afterCalls, fetches int
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").
			SetAfterQueryHook(func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				afterCalls++
			}).
			Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				fetches++
				return &core.CursorPageResult[CursorTestEntity]{}, nil
			})

		cur, err := b.OpenCursor(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertNoError(t, cur.Close())
		if fetches != 0 || afterCalls != 0 {
			t.Fatalf("expected 0 fetches and 0 afterHooks when closed immediately, got fetches=%d after=%d", fetches, afterCalls)
		}
		if cur.Next() || cur.NextBatch() {
			t.Fatal("closed cursor must return false on Next/NextBatch")
		}
	})

	t.Run("empty_result_fires_after_hook_once", func(t *testing.T) {
		t.Parallel()
		var afterSizes []int
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").
			SetAfterQueryHook(func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				qbtest.AssertNoError(t, err)
				afterSizes = append(afterSizes, len(result.GetItems()))
			}).
			Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				return &core.CursorPageResult[CursorTestEntity]{}, nil
			})

		cur, err := b.OpenCursor(t.Context())
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		if cur.Next() {
			t.Fatal("expected empty cursor Next()=false")
		}
		qbtest.AssertNoError(t, cur.Err())
		if !slices.Equal(afterSizes, []int{0}) {
			t.Fatalf("expected 1 empty AfterQueryHook call, got %v", afterSizes)
		}
	})

	t.Run("context_cancellation_stops_before_next_batch", func(t *testing.T) {
		t.Parallel()
		cancelCtx, cancel := context.WithCancel(t.Context())
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").SetLimit(2).SetNeedPagination(false).Use(
			func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}},
					NextCursorValues: []any{uint32(2)},
				}, nil
			},
		)

		cur, err := b.OpenCursor(cancelCtx)
		qbtest.AssertNoError(t, err)
		defer func() { _ = cur.Close() }()

		if !cur.Next() || !cur.Next() {
			t.Fatal("expected 2 items in first batch")
		}
		cancel()
		if cur.Next() {
			t.Fatal("expected Next()=false after context cancel")
		}
		qbtest.AssertErrorIs(t, cur.Err(), context.Canceled)
	})
}
