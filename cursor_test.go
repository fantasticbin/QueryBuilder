package builder

import (
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	"github.com/olivere/elastic/v7"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

// CursorTestEntity 游标查询测试实体
type CursorTestEntity struct {
	ID        uint32 `json:"id" gorm:"column:id"`
	Name      string `json:"name" gorm:"column:name"`
	CreatedAt int64  `json:"created_at" bson:"created_at" gorm:"column:created_at"`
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

// TestCursor_NormalIteration 测试正常分批遍历
func TestCursor_NormalIteration(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		switch callCount {
		case 1:
			// 首次查询，cursorValues 应为 nil
			if cursorValues != nil {
				t.Errorf("首次查询 cursorValues 应为 nil, got %v", cursorValues)
			}
			return []*CursorTestEntity{
				{ID: 1, Name: "Alice", CreatedAt: 100},
				{ID: 2, Name: "Bob", CreatedAt: 200},
			}, []any{uint32(2)}, 0, false, nil
		case 2:
			// 第二次查询，cursorValues 应为 [2]（上一批最后一条的 ID）
			if len(cursorValues) != 1 || cursorValues[0] != uint32(2) {
				t.Errorf("第二次查询 cursorValues 应为 [2], got %v", cursorValues)
			}
			return []*CursorTestEntity{
				{ID: 3, Name: "Charlie", CreatedAt: 300},
			}, []any{uint32(3)}, 0, false, nil // 返回 1 条 < batchSize，终止
		default:
			t.Error("不应有第三次调用")
			return nil, nil, 0, false, nil
		}
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	if callCount != 2 {
		t.Errorf("expected 2 batch calls, got %d", callCount)
	}
}

// TestCursor_EmptyFirstBatch 测试首批返回空数据
func TestCursor_EmptyFirstBatch(t *testing.T) {
	ctx := context.Background()
	batchSize := 10
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return []*CursorTestEntity{}, nil, 0, false, nil
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	count := 0
	for cur.Next() {
		count++
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if count != 0 {
		t.Errorf("expected 0 results, got %d", count)
	}
}

// TestCursor_ErrorHandling 测试查询错误处理及 Close 不清除已记录错误
func TestCursor_ErrorHandling(t *testing.T) {
	ctx := context.Background()
	batchSize := 10
	expectedErr := errors.New("database connection failed")
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return nil, nil, 0, false, expectedErr
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	if cur.Next() {
		t.Fatal("expected Next()=false on fetch error")
	}

	if err := cur.Close(); err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
	// Close 不会清除已记录的迭代错误
	gotErr := cur.Err()
	if gotErr == nil {
		t.Error("expected error, got nil")
	}
	if !errors.Is(gotErr, expectedErr) {
		t.Errorf("expected error %v, got %v", expectedErr, gotErr)
	}
}

// TestCursor_BreakEarlyTermination 测试提前退出并 Close 不会拉取下一批
func TestCursor_BreakEarlyTermination(t *testing.T) {
	ctx := context.Background()
	batchSize := 10
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		// 返回满批数据
		items := make([]*CursorTestEntity, batchSize)
		for i := range items {
			items[i] = &CursorTestEntity{ID: uint32(callCount*batchSize + i + 1), Name: "test"}
		}
		lastID := items[len(items)-1].ID
		return items, []any{lastID}, 0, false, nil
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	count := 0
	for cur.Next() {
		count++
		if count >= 3 {
			break // 只取 3 条就终止
		}
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if count != 3 {
		t.Errorf("expected 3 results before break, got %d", count)
	}
	// fetchBatch 应该只被调用 1 次（第一批 10 条，取了 3 条就 break）
	if callCount != 1 {
		t.Errorf("expected 1 batch call, got %d", callCount)
	}
}

// TestCursor_ContextCancellation 测试 context 取消
func TestCursor_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		return []*CursorTestEntity{
			{ID: uint32(callCount*2 - 1), Name: "test1"},
			{ID: uint32(callCount * 2), Name: "test2"},
		}, []any{uint32(callCount * 2)}, 0, false, nil
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	count := 0
	for cur.Next() {
		count++
		if count == 2 {
			cancel() // 第一批遍历完后取消 context
		}
	}

	gotErr := cur.Err()
	if gotErr == nil {
		t.Error("expected context cancellation error, got nil")
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Errorf("expected context.Canceled error, got %v", gotErr)
	}
}

// TestCursor_NoCursorFields 测试未设置游标字段时，Cursor 正常返回空结果
// 注意：cursorFields 的校验已统一在 OpenCursor / QueryPage 入口处完成
func TestCursor_NoCursorFields(t *testing.T) {
	ctx := context.Background()
	batchSize := 10
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return nil, nil, 0, false, nil
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	var count int
	for cur.Next() {
		count++
	}
	if err := cur.Err(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	if count != 0 {
		t.Errorf("expected 0 items, got %d", count)
	}
}

// TestCursor_MultiFieldCursor 测试多字段游标
func TestCursor_MultiFieldCursor(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		switch callCount {
		case 1:
			if cursorValues != nil {
				t.Errorf("首次查询 cursorValues 应为 nil, got %v", cursorValues)
			}
			return []*CursorTestEntity{
				{ID: 1, Name: "Alice", CreatedAt: 100},
				{ID: 2, Name: "Bob", CreatedAt: 100},
			}, []any{int64(100), uint32(2)}, 0, false, nil
		case 2:
			// 应该提取到 [100, 2]（CreatedAt=100, ID=2）
			if len(cursorValues) != 2 {
				t.Errorf("expected 2 cursor values, got %d", len(cursorValues))
			} else {
				if cursorValues[0] != int64(100) {
					t.Errorf("expected cursor[0]=100, got %v", cursorValues[0])
				}
				if cursorValues[1] != uint32(2) {
					t.Errorf("expected cursor[1]=2, got %v", cursorValues[1])
				}
			}
			return []*CursorTestEntity{
				{ID: 3, Name: "Charlie", CreatedAt: 200},
			}, []any{int64(200), uint32(3)}, 0, false, nil
		default:
			return nil, nil, 0, false, nil
		}
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
}

// TestCursor_CustomNextCursorValues 测试自定义 nextCursorValues（ES 场景）
func TestCursor_CustomNextCursorValues(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		switch callCount {
		case 1:
			// 返回自定义的 nextCursorValues（模拟 ES sort values）
			return []*CursorTestEntity{
				{ID: 1, Name: "Alice"},
				{ID: 2, Name: "Bob"},
			}, []any{float64(1.5), "doc_2"}, 0, false, nil
		case 2:
			// 验证传入的是上一批返回的自定义 cursorValues
			if len(cursorValues) != 2 {
				t.Errorf("expected 2 cursor values, got %d", len(cursorValues))
			} else {
				if cursorValues[0] != float64(1.5) {
					t.Errorf("expected cursor[0]=1.5, got %v", cursorValues[0])
				}
				if cursorValues[1] != "doc_2" {
					t.Errorf("expected cursor[1]='doc_2', got %v", cursorValues[1])
				}
			}
			return []*CursorTestEntity{
				{ID: 3, Name: "Charlie"},
			}, nil, 0, false, nil
		default:
			return nil, nil, 0, false, nil
		}
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
}

// TestListQueryCursor_WithMockQuerier 测试 List.QueryCursor 使用 MockQuerier
func TestListQueryCursor_WithMockQuerier(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().Use(gomock.Any()).Return(mockQuerier)

	// 模拟 QueryCursor 返回一个简单的迭代器
	expectedItems := []*CursorTestEntity{
		{ID: 1, Name: "Alice"},
		{ID: 2, Name: "Bob"},
	}
	mockSeq := func(yield func(*CursorTestEntity, error) bool) {
		for _, item := range expectedItems {
			if !yield(item, nil) {
				return
			}
		}
	}
	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](mockSeq))

	// 创建一个简单的日志中间件
	logMiddleware := func(ctx context.Context, builder Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
		return next(ctx)
	}

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)
	list.Use(logMiddleware)

	seq := list.QueryCursor(ctx, WithCursorField("ID"), WithLimit(10))

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 2 {
		t.Errorf("expected 2 results, got %d", len(results))
	}
}

// TestCursor_WithInitialCursorValues 测试传入初始游标值（方案B 底层验证）
func TestCursor_WithInitialCursorValues(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		switch callCount {
		case 1:
			// 首次查询，cursorValues 应为传入的初始值 [100]
			if len(cursorValues) != 1 {
				t.Errorf("首次查询 cursorValues 长度应为 1, got %d", len(cursorValues))
			} else if cursorValues[0] != uint32(100) {
				t.Errorf("首次查询 cursorValues[0] 应为 100, got %v", cursorValues[0])
			}
			return []*CursorTestEntity{
				{ID: 101, Name: "Alice"},
				{ID: 102, Name: "Bob"},
			}, []any{uint32(102)}, 0, false, nil
		case 2:
			// 第二次查询，cursorValues 应为上一批最后一条的 ID [102]
			if len(cursorValues) != 1 || cursorValues[0] != uint32(102) {
				t.Errorf("第二次查询 cursorValues 应为 [102], got %v", cursorValues)
			}
			return []*CursorTestEntity{
				{ID: 103, Name: "Charlie"},
			}, []any{uint32(103)}, 0, false, nil
		default:
			return nil, nil, 0, false, nil
		}
	}

	initialValues := []any{uint32(100)}
	cur := newTestCursor[CursorTestEntity](ctx, batchSize, initialValues, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	if callCount != 2 {
		t.Errorf("expected 2 batch calls, got %d", callCount)
	}
}

// TestCursor_WithMultiFieldInitialValues 测试多字段初始游标值
func TestCursor_WithMultiFieldInitialValues(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		switch callCount {
		case 1:
			// 首次查询，cursorValues 应为传入的初始值 [500, 10]
			if len(cursorValues) != 2 {
				t.Errorf("首次查询 cursorValues 长度应为 2, got %d", len(cursorValues))
			} else {
				if cursorValues[0] != int64(500) {
					t.Errorf("首次查询 cursorValues[0] 应为 500, got %v", cursorValues[0])
				}
				if cursorValues[1] != uint32(10) {
					t.Errorf("首次查询 cursorValues[1] 应为 10, got %v", cursorValues[1])
				}
			}
			return []*CursorTestEntity{
				{ID: 11, Name: "Alice", CreatedAt: 600},
			}, nil, 0, false, nil
		default:
			return nil, nil, 0, false, nil
		}
	}

	initialValues := []any{int64(500), uint32(10)}
	cur := newTestCursor[CursorTestEntity](ctx, batchSize, initialValues, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 1 {
		t.Errorf("expected 1 result, got %d", len(results))
	}
}

// TestResolveInitialCursorValues_CursorValuesPriority 测试 cursorValues 优先级高于 start
func TestResolveInitialCursorValues_CursorValuesPriority(t *testing.T) {
	g := NewGormBuilder[CursorTestEntity](nil)
	g.SetCursorField("ID")
	g.SetCursorValue(int64(999), "extra")
	g.SetStart(50)

	result := resolveInitialCursorValues(g.builder.cursorValues, g.builder.start)

	if len(result) != 2 {
		t.Fatalf("expected 2 values, got %d", len(result))
	}
	if result[0] != int64(999) {
		t.Errorf("expected result[0]=999, got %v", result[0])
	}
	if result[1] != "extra" {
		t.Errorf("expected result[1]='extra', got %v", result[1])
	}
}

// TestResolveInitialCursorValues_StartFallback 测试仅 start > 0 时回退为 []any{start}（方案A）
func TestResolveInitialCursorValues_StartFallback(t *testing.T) {
	g := NewGormBuilder[CursorTestEntity](nil)
	g.SetCursorField("ID")
	g.SetStart(42)

	result := resolveInitialCursorValues(g.builder.cursorValues, g.builder.start)

	if len(result) != 1 {
		t.Fatalf("expected 1 value, got %d", len(result))
	}
	if result[0] != uint32(42) {
		t.Errorf("expected result[0]=42 (uint32), got %v (%T)", result[0], result[0])
	}
}

// TestResolveInitialCursorValues_NeitherSet 测试都未设置时返回 nil
func TestResolveInitialCursorValues_NeitherSet(t *testing.T) {
	g := NewGormBuilder[CursorTestEntity](nil)
	g.SetCursorField("ID")

	result := resolveInitialCursorValues(g.builder.cursorValues, g.builder.start)

	if result != nil {
		t.Errorf("expected nil, got %v", result)
	}
}

// TestListQueryCursor_WithCursorValueOption 测试 List.QueryCursor 通过 WithCursorValue 传递初始游标值
func TestListQueryCursor_WithCursorValueOption(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：SetStart、SetLimit、SetCursorField、SetCursorValue 都应被调用
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("created_at", "id").Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorValue(int64(500), uint32(10)).Return(mockQuerier)

	// 模拟 QueryCursor 返回迭代器
	expectedItems := []*CursorTestEntity{
		{ID: 11, Name: "Alice", CreatedAt: 600},
	}
	mockSeq := func(yield func(*CursorTestEntity, error) bool) {
		for _, item := range expectedItems {
			if !yield(item, nil) {
				return
			}
		}
	}
	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](mockSeq))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("created_at", "id"),
		WithCursorValue(int64(500), uint32(10)),
		WithLimit(10),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 1 {
		t.Errorf("expected 1 result, got %d", len(results))
	}
}

// TestListQueryCursor_WithStartOption 测试 List.QueryCursor 通过 WithStart 传递初始游标值（方案A）
func TestListQueryCursor_WithStartOption(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：SetLimit、SetCursorField、SetStart 都应被调用
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().SetStart(uint32(100)).Return(mockQuerier)

	// 模拟 QueryCursor 返回迭代器
	expectedItems := []*CursorTestEntity{
		{ID: 101, Name: "Alice"},
		{ID: 102, Name: "Bob"},
	}
	mockSeq := func(yield func(*CursorTestEntity, error) bool) {
		for _, item := range expectedItems {
			if !yield(item, nil) {
				return
			}
		}
	}
	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](mockSeq))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("ID"),
		WithStart(100),
		WithLimit(10),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 2 {
		t.Errorf("expected 2 results, got %d", len(results))
	}
}

// TestCursor_NeedTotalCollectsFirstBatch 测试 Cursor 在 needTotal=true 时保留首批次总数
func TestCursor_NeedTotalCollectsFirstBatch(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		switch callCount {
		case 1:
			// 首批次：isFirstBatch 应为 true，返回 total=100
			if !isFirstBatch {
				t.Error("首批次 isFirstBatch 应为 true")
			}
			return []*CursorTestEntity{
				{ID: 1, Name: "Alice"},
				{ID: 2, Name: "Bob"},
			}, []any{uint32(2)}, 100, false, nil
		case 2:
			// 第二批次：isFirstBatch 应为 false，total 返回 0（不再查 Count）
			if isFirstBatch {
				t.Error("第二批次 isFirstBatch 应为 false")
			}
			return []*CursorTestEntity{
				{ID: 3, Name: "Charlie"},
			}, []any{uint32(3)}, 0, false, nil
		default:
			return nil, nil, 0, false, nil
		}
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, true, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	// 验证 Total() 保留了首批次返回的总数
	if cur.Total() != 100 {
		t.Errorf("expected total=100, got %d", cur.Total())
	}
	if callCount != 2 {
		t.Errorf("expected 2 batch calls, got %d", callCount)
	}
}

// TestCursor_NeedTotalFalseReportsBatchLen 测试 needTotal=false 时返回当前批记录数
func TestCursor_NeedTotalFalseReportsBatchLen(t *testing.T) {
	ctx := context.Background()
	batchSize := 10
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return []*CursorTestEntity{
			{ID: 1, Name: "Alice"},
		}, nil, 50, false, nil
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, false, fetchBatch)
	defer func() { _ = cur.Close() }()

	count := 0
	for cur.Next() {
		count++
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if count != 1 {
		t.Errorf("expected 1 result, got %d", count)
	}
	if cur.Total() != 1 {
		t.Errorf("expected Total()=1 when needTotal=false, got %d", cur.Total())
	}
}

// TestCursor_SingleBatchMode 测试 singleBatch=true（needPagination=true）只获取单批次
func TestCursor_SingleBatchMode(t *testing.T) {
	ctx := context.Background()
	batchSize := 3
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		// 返回满批数据（3 条 == batchSize）
		return []*CursorTestEntity{
			{ID: 1, Name: "Alice"},
			{ID: 2, Name: "Bob"},
			{ID: 3, Name: "Charlie"},
		}, []any{uint32(3)}, 50, false, nil
	}

	// singleBatch=true，即使返回满批数据也应在第一批后终止
	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, true, true, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	// singleBatch 模式下只应调用一次 fetchBatch
	if callCount != 1 {
		t.Errorf("expected 1 batch call in singleBatch mode, got %d", callCount)
	}
	// 验证 total 仍然被正确收集
	if cur.Total() != 50 {
		t.Errorf("expected total=50, got %d", cur.Total())
	}
}

// TestCursor_SingleBatchWithNeedTotal 测试 singleBatch + needTotal 组合
// 模拟 needPagination=true 场景下只取一页数据但仍需要总数
func TestCursor_SingleBatchWithNeedTotal(t *testing.T) {
	ctx := context.Background()
	batchSize := 2
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		if !isFirstBatch {
			t.Error("singleBatch 模式下不应有第二次调用")
		}
		return []*CursorTestEntity{
			{ID: 1, Name: "Alice", CreatedAt: 100},
			{ID: 2, Name: "Bob", CreatedAt: 200},
		}, []any{int64(200), uint32(2)}, 999, false, nil
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, true, true, fetchBatch)
	defer func() { _ = cur.Close() }()

	var results []*CursorTestEntity
	for cur.Next() {
		results = append(results, cur.Item())
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(results) != 2 {
		t.Errorf("expected 2 results, got %d", len(results))
	}
	if cur.Total() != 999 {
		t.Errorf("expected total=999, got %d", cur.Total())
	}
}

// TestCursor_IsFirstBatchFlag 测试 isFirstBatch 标记在多批次中的正确传递
func TestCursor_IsFirstBatchFlag(t *testing.T) {
	ctx := context.Background()
	batchSize := 1
	var firstBatchFlags []bool
	callCount := 0
	fetchBatch := func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		callCount++
		firstBatchFlags = append(firstBatchFlags, isFirstBatch)
		if callCount <= 3 {
			return []*CursorTestEntity{
				{ID: uint32(callCount), Name: "test"},
			}, []any{uint32(callCount)}, 42, false, nil
		}
		return nil, nil, 0, false, nil // 第四次返回空，终止
	}

	cur := newTestCursor[CursorTestEntity](ctx, batchSize, nil, false, true, fetchBatch)
	defer func() { _ = cur.Close() }()

	for cur.Next() {
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 验证 isFirstBatch 标记：第一次为 true，后续为 false
	if len(firstBatchFlags) != 4 {
		t.Fatalf("expected 4 batch calls, got %d", len(firstBatchFlags))
	}
	if !firstBatchFlags[0] {
		t.Error("expected firstBatchFlags[0]=true")
	}
	for i := 1; i < len(firstBatchFlags); i++ {
		if firstBatchFlags[i] {
			t.Errorf("expected firstBatchFlags[%d]=false, got true", i)
		}
	}
	// 只有首批次的 total 被收集
	if cur.Total() != 42 {
		t.Errorf("expected total=42 (from first batch), got %d", cur.Total())
	}
}

// TestListQueryCursor_WithNeedTotalTrue 测试 List.QueryCursor 传递 needTotal=true
func TestListQueryCursor_WithNeedTotalTrue(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：验证 SetNeedTotal(true) 被正确传递
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(true).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)

	expectedItems := []*CursorTestEntity{
		{ID: 1, Name: "Alice"},
	}
	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](func(yield func(*CursorTestEntity, error) bool) {
		for _, item := range expectedItems {
			if !yield(item, nil) {
				return
			}
		}
	}))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("ID"),
		WithNeedTotal(true),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 1 {
		t.Errorf("expected 1 result, got %d", len(results))
	}
}

// TestListQueryCursor_WithNeedTotalFalse 测试 List.QueryCursor 传递 needTotal=false
func TestListQueryCursor_WithNeedTotalFalse(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：验证 SetNeedTotal(false) 被正确传递
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(false).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)

	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](func(yield func(*CursorTestEntity, error) bool) {
		yield(&CursorTestEntity{ID: 1, Name: "Alice"}, nil)
	}))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("ID"),
		WithNeedTotal(false),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 1 {
		t.Errorf("expected 1 result, got %d", len(results))
	}
}

// TestListQueryCursor_WithNeedPaginationTrue 测试 List.QueryCursor 传递 needPagination=true（单批次模式）
func TestListQueryCursor_WithNeedPaginationTrue(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：验证 SetNeedPagination(true) 被正确传递
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(true).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)

	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](func(yield func(*CursorTestEntity, error) bool) {
		yield(&CursorTestEntity{ID: 1, Name: "Alice"}, nil)
		yield(&CursorTestEntity{ID: 2, Name: "Bob"}, nil)
	}))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("ID"),
		WithNeedPagination(true),
		WithLimit(10),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 2 {
		t.Errorf("expected 2 results, got %d", len(results))
	}
}

// TestListQueryCursor_WithNeedPaginationFalse 测试 List.QueryCursor 传递 needPagination=false（全量遍历模式）
func TestListQueryCursor_WithNeedPaginationFalse(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：验证 SetNeedPagination(false) 被正确传递
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(false).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)

	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](func(yield func(*CursorTestEntity, error) bool) {
		for i := uint32(1); i <= 5; i++ {
			if !yield(&CursorTestEntity{ID: i, Name: "test"}, nil) {
				return
			}
		}
	}))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("ID"),
		WithNeedPagination(false),
		WithLimit(10),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 5 {
		t.Errorf("expected 5 results, got %d", len(results))
	}
}

// TestListQueryCursor_WithNeedPaginationAndNeedTotal 测试 List.QueryCursor 同时传递 needPagination=true 和 needTotal=true
func TestListQueryCursor_WithNeedPaginationAndNeedTotal(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	// 设置预期调用：验证两个选项都被正确传递
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(true).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(true).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("created_at", "id").Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorValue(int64(100), uint32(5)).Return(mockQuerier)

	mockQuerier.EXPECT().QueryCursor(ctx).Return(iter.Seq2[*CursorTestEntity, error](func(yield func(*CursorTestEntity, error) bool) {
		yield(&CursorTestEntity{ID: 6, Name: "Alice", CreatedAt: 200}, nil)
		yield(&CursorTestEntity{ID: 7, Name: "Bob", CreatedAt: 300}, nil)
	}))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	seq := list.QueryCursor(ctx,
		WithCursorField("created_at", "id"),
		WithCursorValue(int64(100), uint32(5)),
		WithNeedPagination(true),
		WithNeedTotal(true),
		WithLimit(10),
	)

	var results []*CursorTestEntity
	for item, err := range seq {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		results = append(results, item)
	}

	if len(results) != 2 {
		t.Errorf("expected 2 results, got %d", len(results))
	}
}

// ==================== QueryPage 测试 ====================

// TestListQueryPage_Basic 测试 List.QueryPage 基本功能
func TestListQueryPage_Basic(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	expectedResult := &core.CursorPageResult[CursorTestEntity]{
		Items: []*CursorTestEntity{
			{ID: 1, Name: "Alice", CreatedAt: 100},
			{ID: 2, Name: "Bob", CreatedAt: 200},
		},
		Total:            50,
		HasMore:          true,
		NextCursorValues: []any{uint32(2)},
	}

	// 设置 Mock 期望
	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(uint32(10)).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().QueryPage(ctx).Return(expectedResult, nil)

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	result, err := list.QueryPage(ctx,
		WithCursorField("ID"),
		WithLimit(10),
	)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if len(result.Items) != 2 {
		t.Errorf("expected 2 items, got %d", len(result.Items))
	}
	if result.Total != 50 {
		t.Errorf("expected total=50, got %d", result.Total)
	}
	if !result.HasMore {
		t.Error("expected HasMore=true")
	}
	if len(result.NextCursorValues) != 1 || result.NextCursorValues[0] != uint32(2) {
		t.Errorf("expected NextCursorValues=[2], got %v", result.NextCursorValues)
	}
}

// TestListQueryPage_NoMore 测试 List.QueryPage 无更多数据的场景
func TestListQueryPage_NoMore(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	expectedResult := &core.CursorPageResult[CursorTestEntity]{
		Items:            []*CursorTestEntity{{ID: 1, Name: "Alice"}},
		Total:            1,
		HasMore:          false,
		NextCursorValues: nil,
	}

	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().QueryPage(ctx).Return(expectedResult, nil)

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	result, err := list.QueryPage(ctx, WithCursorField("ID"))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.HasMore {
		t.Error("expected HasMore=false")
	}
	if result.NextCursorValues != nil {
		t.Errorf("expected NextCursorValues=nil, got %v", result.NextCursorValues)
	}
}

// TestListQueryPage_WithCursorValue 测试 List.QueryPage 传递游标初始值
func TestListQueryPage_WithCursorValue(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	expectedResult := &core.CursorPageResult[CursorTestEntity]{
		Items:            []*CursorTestEntity{{ID: 11, Name: "Alice", CreatedAt: 600}},
		Total:            0,
		HasMore:          false,
		NextCursorValues: nil,
	}

	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(uint32(10)).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("created_at", "id").Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorValue(int64(500), uint32(10)).Return(mockQuerier)
	mockQuerier.EXPECT().QueryPage(ctx).Return(expectedResult, nil)

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	result, err := list.QueryPage(ctx,
		WithCursorField("created_at", "id"),
		WithCursorValue(int64(500), uint32(10)),
		WithLimit(10),
	)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Items) != 1 {
		t.Errorf("expected 1 item, got %d", len(result.Items))
	}
}

// TestListQueryPage_Error 测试 List.QueryPage 错误处理
func TestListQueryPage_Error(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().QueryPage(ctx).Return(nil, errors.New("query failed"))

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)

	result, err := list.QueryPage(ctx, WithCursorField("ID"))

	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if result != nil {
		t.Errorf("expected nil result, got %v", result)
	}
}

func TestParseCursorSortFields_MixedDirections(t *testing.T) {
	fields := parseCursorSortFields([]string{"-created_at", "id", "+score"})
	if len(fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(fields))
	}
	if fields[0].Field != "created_at" || fields[0].Asc {
		t.Fatalf("unexpected field[0]: %+v", fields[0])
	}
	if fields[1].Field != "id" || !fields[1].Asc {
		t.Fatalf("unexpected field[1]: %+v", fields[1])
	}
	if fields[2].Field != "score" || !fields[2].Asc {
		t.Fatalf("unexpected field[2]: %+v", fields[2])
	}
	if _, uniform := isUniformCursorDirection(fields); uniform {
		t.Fatalf("expected mixed direction")
	}
}

func TestMongoBuildCursorSort_MixedDirections(t *testing.T) {
	b := &MongoBuilder[CursorTestEntity]{}
	b.builder.cursorFields = []string{"-created_at", "id"}
	b.builder.parsedCursorFields = parseCursorSortFields(b.builder.cursorFields)

	sortDoc := b.buildCursorSort()
	if len(sortDoc) != 2 {
		t.Fatalf("expected 2 sort fields, got %d", len(sortDoc))
	}
	if sortDoc[0].Key != "created_at" || sortDoc[0].Value != -1 {
		t.Fatalf("unexpected first sort: %+v", sortDoc[0])
	}
	if sortDoc[1].Key != "id" || sortDoc[1].Value != 1 {
		t.Fatalf("unexpected second sort: %+v", sortDoc[1])
	}
}

func TestMongoBuildCursorProjectionIncludesCursorFields(t *testing.T) {
	b := &MongoBuilder[CursorTestEntity]{}
	b.builder.fields = []string{"name"}
	b.builder.cursorFields = []string{"created_at", "_id"}
	b.builder.parsedCursorFields = parseCursorSortFields(b.builder.cursorFields)

	projection := b.buildCursorProjection()
	keys := make([]string, 0, len(projection))
	for _, field := range projection {
		keys = append(keys, field.Key)
	}

	want := []string{"name", "created_at", "_id"}
	if len(keys) != len(want) {
		t.Fatalf("expected projection keys %v, got %v", want, keys)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("expected projection keys %v, got %v", want, keys)
		}
	}
}

// TestListQueryPage_WithMiddleware 测试 List.QueryPage 中间件传递
func TestListQueryPage_WithMiddleware(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	expectedResult := &core.CursorPageResult[CursorTestEntity]{
		Items:   []*CursorTestEntity{{ID: 1, Name: "Alice"}},
		HasMore: false,
	}

	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().Use(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().QueryPage(ctx).Return(expectedResult, nil)

	logMiddleware := func(ctx context.Context, builder Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
		return next(ctx)
	}

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)
	list.Use(logMiddleware)

	result, err := list.QueryPage(ctx, WithCursorField("ID"))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Items) != 1 {
		t.Errorf("expected 1 item, got %d", len(result.Items))
	}
}

func TestExecutePageWithMiddlewaresUsesCursorPageResult(t *testing.T) {
	ctx := context.Background()
	var middlewareSawPage bool
	var hookSawPage bool

	mc := &middlewareContext[CursorTestEntity]{
		limit:     2,
		needTotal: true,
		onStartTime: func(time.Time) {
		},
		middlewares: []Middleware[CursorTestEntity]{
			func(ctx context.Context, builder Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				result, err := next(ctx)
				page, ok := result.(*core.CursorPageResult[CursorTestEntity])
				if !ok {
					t.Fatalf("expected middleware to receive CursorPageResult, got %T", result)
				}
				if !page.HasMore || len(page.NextCursorValues) != 1 || page.NextCursorValues[0] != uint32(2) {
					t.Fatalf("middleware received incomplete page metadata: %+v", page)
				}
				middlewareSawPage = true
				return result, err
			},
		},
		afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
			page, ok := result.(*core.CursorPageResult[CursorTestEntity])
			if !ok {
				t.Fatalf("expected hook to receive CursorPageResult, got %T", result)
			}
			if !page.HasMore || len(page.NextCursorValues) != 1 || page.NextCursorValues[0] != uint32(2) {
				t.Fatalf("hook received incomplete page metadata: %+v", page)
			}
			hookSawPage = true
		},
	}

	result, err := mc.executePageWithMiddlewares(ctx, func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return []*CursorTestEntity{
			{ID: 1, Name: "Alice"},
			{ID: 2, Name: "Bob"},
		}, []any{uint32(2)}, 10, true, nil
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !middlewareSawPage {
		t.Fatal("expected middleware to inspect page result")
	}
	if !hookSawPage {
		t.Fatal("expected after hook to inspect page result")
	}
	if result.Total != 10 || !result.HasMore || len(result.NextCursorValues) != 1 {
		t.Fatalf("unexpected page result: %+v", result)
	}
}

// TestListQueryPage_WithHooks 测试 List.QueryPage 钩子传递
func TestListQueryPage_WithHooks(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockQuerier := NewMockQuerier[CursorTestEntity](ctrl)

	expectedResult := &core.CursorPageResult[CursorTestEntity]{
		Items:   []*CursorTestEntity{{ID: 1, Name: "Alice"}},
		HasMore: false,
	}

	beforeHook := func(ctx context.Context) context.Context { return ctx }
	afterHook := func(ctx context.Context, result core.Result[CursorTestEntity], err error) {}

	mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetCursorField("ID").Return(mockQuerier)
	mockQuerier.EXPECT().SetBeforeQueryHook(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().SetAfterQueryHook(gomock.Any()).Return(mockQuerier)
	mockQuerier.EXPECT().QueryPage(ctx).Return(expectedResult, nil)

	list := NewList[CursorTestEntity]()
	list.SetQuerier(mockQuerier)
	list.SetBeforeQueryHook(beforeHook)
	list.SetAfterQueryHook(afterHook)

	result, err := list.QueryPage(ctx, WithCursorField("ID"))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Items) != 1 {
		t.Errorf("expected 1 item, got %d", len(result.Items))
	}
}

// TestListQueryPage_UnsupportedDataSource 测试 List.QueryPage 在未知数据源上返回 ErrDataSourceInvalid
func TestListQueryPage_UnsupportedDataSource(t *testing.T) {
	ctx := context.Background()

	list := NewList[CursorTestEntity]()
	list.SetDataSource(core.DataSource(99))

	result, err := list.QueryPage(ctx, WithCursorField("ID"), WithData(&core.DBProxy{}))

	if !errors.Is(err, ErrDataSourceInvalid) {
		t.Fatalf("expected ErrDataSourceInvalid, got: %v", err)
	}
	if result != nil {
		t.Errorf("expected nil result, got %v", result)
	}
}

func TestGetQueryMetaUsesCursorOverlay(t *testing.T) {
	b := NewGormBuilder[CursorTestEntity](core.NewDBProxyWithAdapters(core.NewGormAdapter(nil)))
	b.SetCursorValue(uint32(1))

	if got := b.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(1) {
		t.Fatalf("configured cursor: %v", got)
	}

	b.OverlayCursorValues([]any{uint32(9)})
	if got := b.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(9) {
		t.Fatalf("overlay cursor: %v", got)
	}

	cloned := b.Clone()
	if got := cloned.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(1) {
		t.Fatalf("clone should keep configured cursor, got %v", got)
	}

	b.finishCursorQuery()
	if got := b.GetQueryMeta().CursorValues; len(got) != 1 || got[0] != uint32(1) {
		t.Fatalf("finishCursorQuery should drop overlay, got %v", got)
	}
}

func TestFinishCursorQueryClearsAutoCursorFields(t *testing.T) {
	b := NewGormBuilder[CursorTestEntity](core.NewDBProxyWithAdapters(core.NewGormAdapter(nil)))
	if err := b.ensureDefaultCursorField(); err != nil {
		t.Fatalf("ensure default cursor field: %v", err)
	}
	if len(b.builder.cursorFields) != 1 || b.builder.cursorFields[0] != "id" {
		t.Fatalf("expected auto id cursor field, got %v", b.builder.cursorFields)
	}

	b.finishCursorQuery()
	if len(b.builder.cursorFields) != 0 {
		t.Fatalf("auto cursor fields should be cleared after finish, got %v", b.builder.cursorFields)
	}

	b.SetCursorField("created_at")
	b.finishCursorQuery()
	if len(b.builder.cursorFields) != 1 || b.builder.cursorFields[0] != "created_at" {
		t.Fatalf("explicit cursor fields should survive finish, got %v", b.builder.cursorFields)
	}
}

func TestQueryModeMapping(t *testing.T) {
	tests := []struct {
		name     string
		mode     queryMode
		isCursor bool
		isPage   bool
		isPIT    bool
		modeName string
	}{
		{name: "list", mode: queryModeList, isCursor: false, isPage: false, isPIT: false, modeName: "list"},
		{name: "cursor", mode: queryModeCursor, isCursor: true, isPage: false, isPIT: false, modeName: "cursor"},
		{name: "cursor_page", mode: queryModeCursorPage, isCursor: true, isPage: true, isPIT: false, modeName: "cursor_page"},
		{name: "pit_cursor", mode: queryModePITCursor, isCursor: true, isPage: true, isPIT: true, modeName: "pit_cursor"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := NewGormBuilder[CursorTestEntity](core.NewDBProxyWithAdapters(core.NewGormAdapter(nil)))
			b.beginQueryMode(tc.mode)
			meta := b.GetQueryMeta()
			if meta.IsCursorQuery != tc.isCursor || meta.IsPageQuery != tc.isPage || meta.IsPITQuery != tc.isPIT || meta.QueryMode() != tc.modeName {
				t.Fatalf("mode %v => meta(cursor=%v,page=%v,pit=%v,mode=%q), want (%v,%v,%v,%q)",
					tc.mode, meta.IsCursorQuery, meta.IsPageQuery, meta.IsPITQuery, meta.QueryMode(),
					tc.isCursor, tc.isPage, tc.isPIT, tc.modeName)
			}
		})
	}
}

func TestCloneResetsCursorRuntimeState(t *testing.T) {
	t.Run("auto_cursor_fields_and_active_mode", func(t *testing.T) {
		b := NewGormBuilder[CursorTestEntity](core.NewDBProxyWithAdapters(core.NewGormAdapter(nil)))
		b.SetCursorValue(uint32(10))
		b.flags.set(cursorCfgActive)
		b.beginQueryMode(queryModePITCursor)
		if err := b.ensureDefaultCursorField(); err != nil {
			t.Fatalf("ensureDefaultCursorField: %v", err)
		}
		b.OverlayCursorValues([]any{uint32(99)})

		cloned := b.Clone()
		meta := cloned.GetQueryMeta()
		if meta.IsCursorQuery || meta.IsPageQuery || meta.IsPITQuery {
			t.Fatalf("cloned builder should reset queryMode, got cursor=%v page=%v pit=%v", meta.IsCursorQuery, meta.IsPageQuery, meta.IsPITQuery)
		}
		if cloned.builder.flags != 0 {
			t.Fatalf("cloned builder should clear runtime flags, got %b", cloned.builder.flags)
		}
		if len(meta.CursorFields) != 0 || len(cloned.builder.parsedCursorFields) != 0 {
			t.Fatalf("cloned builder should drop auto-injected cursor fields, got %v / %v", meta.CursorFields, cloned.builder.parsedCursorFields)
		}
		if len(meta.CursorValues) != 1 || meta.CursorValues[0] != uint32(10) {
			t.Fatalf("cloned builder should keep configured cursor values, got %v", meta.CursorValues)
		}

		// 原 builder 的运行态不应被 Clone 破坏
		origMeta := b.GetQueryMeta()
		if !origMeta.IsCursorQuery || !origMeta.IsPageQuery || !origMeta.IsPITQuery {
			t.Fatalf("original builder mode should remain intact, got %+v", origMeta)
		}
		if !b.builder.flags.has(cursorCfgActive) || !b.builder.flags.has(cursorCfgFieldsAuto) || !b.builder.flags.has(cursorCfgOverlaySet) {
			t.Fatalf("original builder flags should remain intact, got %b", b.builder.flags)
		}
	})

	t.Run("explicit_cursor_fields_preserved", func(t *testing.T) {
		b := NewGormBuilder[CursorTestEntity](core.NewDBProxyWithAdapters(core.NewGormAdapter(nil)))
		b.SetCursorField("-created_at", "id")
		b.flags.set(cursorCfgActive)
		b.beginQueryMode(queryModeCursor)

		cloned := b.Clone()
		meta := cloned.GetQueryMeta()
		if meta.IsCursorQuery || cloned.builder.flags != 0 {
			t.Fatalf("cloned builder should reset mode and flags, got meta=%+v flags=%b", meta, cloned.builder.flags)
		}
		if len(meta.CursorFields) != 2 || meta.CursorFields[0] != "-created_at" || meta.CursorFields[1] != "id" {
			t.Fatalf("cloned builder should preserve explicit cursor fields, got %v", meta.CursorFields)
		}
	})
}

func TestResolveQueryTotalTreatsZeroAsExactCount(t *testing.T) {
	if got := resolveQueryTotal(true, 3, 0); got != 0 {
		t.Fatalf("needTotal with count 0 should stay 0, got %d", got)
	}
	if got := resolveQueryTotal(false, 3, 0); got != 3 {
		t.Fatalf("needTotal=false should fall back to item count, got %d", got)
	}
	if got := resolveQueryTotal(true, 3, 10); got != 10 {
		t.Fatalf("needTotal should use count result, got %d", got)
	}
}

func TestOpenCursorAfterHookIsPerBatch(t *testing.T) {
	var hookSizes []int
	stub := &cursorPipelineStub{
		meta: core.QueryMeta{Limit: 2, NeedPagination: false, IsCursorQuery: true},
	}
	mc := &middlewareContext[CursorTestEntity]{
		querierRef: stub,
		afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
			hookSizes = append(hookSizes, len(result.GetItems()))
		},
		limit: 2,
		onStartTime: func(time.Time) {
		},
	}

	cur := mc.openCursor(context.Background(), func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		if isFirstBatch {
			return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 3, false, nil
		}
		return []*CursorTestEntity{{ID: 3}}, []any{uint32(3)}, 0, false, nil
	}, nil)
	defer func() { _ = cur.Close() }()

	var n int
	for cur.Next() {
		n++
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 items, got %d", n)
	}
	if len(hookSizes) != 2 || hookSizes[0] != 2 || hookSizes[1] != 1 {
		t.Fatalf("expected per-batch hook sizes [2 1], got %v", hookSizes)
	}
}

func TestOpenCursorAfterHookFiresOnceOnEmptyResult(t *testing.T) {
	var hookSizes []int
	var hookErr error
	stub := &cursorPipelineStub{
		meta: core.QueryMeta{Limit: 2, NeedPagination: false, IsCursorQuery: true},
	}
	mc := &middlewareContext[CursorTestEntity]{
		querierRef: stub,
		afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
			hookSizes = append(hookSizes, len(result.GetItems()))
			hookErr = err
		},
		limit: 2,
		onStartTime: func(time.Time) {
		},
	}

	cur := mc.openCursor(context.Background(), func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		return nil, nil, 0, false, nil
	}, nil)
	defer func() { _ = cur.Close() }()

	for cur.Next() {
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hookErr != nil {
		t.Fatalf("expected nil hook error, got %v", hookErr)
	}
	if len(hookSizes) != 1 || hookSizes[0] != 0 {
		t.Fatalf("expected one empty-result hook, got %v", hookSizes)
	}
}

func TestOpenCursorWithMiddlewaresRestoresCachedNextCursor(t *testing.T) {
	seen := make([][]any, 0, 2)
	backendCalls := 0
	stub := &cursorPipelineStub{
		meta: core.QueryMeta{
			DataSource:     core.Gorm,
			Limit:          2,
			NeedPagination: false,
			IsCursorQuery:  true,
			CursorFields:   []string{"id"},
		},
	}
	stub.middlewares = []Middleware[CursorTestEntity]{
		func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
			cursor := append([]any(nil), q.GetQueryMeta().CursorValues...)
			seen = append(seen, cursor)
			if len(cursor) > 0 {
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 3, Name: "cached"}},
					NextCursorValues: []any{uint32(3)},
				}, nil
			}
			return next(ctx)
		},
	}

	mc := newMiddlewareContext[CursorTestEntity](stub)
	cur := mc.openCursor(context.Background(), func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		backendCalls++
		if !isFirstBatch || cursorValues != nil {
			t.Fatalf("backend should only run the first batch, cursor=%v first=%v", cursorValues, isFirstBatch)
		}
		return []*CursorTestEntity{
			{ID: 1, Name: "Alice"},
			{ID: 2, Name: "Bob"},
		}, []any{uint32(2)}, 0, false, nil
	}, nil)
	defer func() { _ = cur.Close() }()

	var names []string
	for cur.Next() {
		names = append(names, cur.Item().Name)
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if backendCalls != 1 {
		t.Fatalf("expected backend once, got %d", backendCalls)
	}
	if len(names) != 3 || names[2] != "cached" {
		t.Fatalf("expected first page plus cached item, got %v", names)
	}
	if len(seen) != 2 {
		t.Fatalf("expected two middleware observations, got %d", len(seen))
	}
	if len(seen[0]) != 0 {
		t.Fatalf("first batch should start without cursor values, got %v", seen[0])
	}
	if len(seen[1]) != 1 || seen[1][0] != uint32(2) {
		t.Fatalf("second batch should use restored cursor [2], got %v", seen[1])
	}
}

type cursorPipelineStub struct {
	meta        core.QueryMeta
	overlay     []any
	overlaySet  bool
	middlewares []Middleware[CursorTestEntity]
}

func (s *cursorPipelineStub) GetQueryMeta() core.QueryMeta {
	meta := s.meta
	if !s.overlaySet {
		return meta
	}
	if s.overlay == nil {
		meta.CursorValues = nil
		return meta
	}
	meta.CursorValues = append([]any(nil), s.overlay...)
	return meta
}

func (s *cursorPipelineStub) OverlayCursorValues(values []any) {
	s.overlaySet = true
	if values == nil {
		s.overlay = nil
		return
	}
	s.overlay = append([]any(nil), values...)
}

func (s *cursorPipelineStub) getMiddlewares() []Middleware[CursorTestEntity] {
	return s.middlewares
}

func (s *cursorPipelineStub) getQuerierRef() Querier[CursorTestEntity] { return s }
func (s *cursorPipelineStub) getBeforeHook() BeforeQueryHook           { return nil }
func (s *cursorPipelineStub) getAfterHook() AfterQueryHook[CursorTestEntity] {
	return nil
}
func (s *cursorPipelineStub) setStartTime(time.Time) {}

func (s *cursorPipelineStub) Use(Middleware[CursorTestEntity]) Querier[CursorTestEntity] {
	return s
}
func (s *cursorPipelineStub) SetStart(uint32) Querier[CursorTestEntity]        { return s }
func (s *cursorPipelineStub) SetLimit(uint32) Querier[CursorTestEntity]        { return s }
func (s *cursorPipelineStub) SetNeedTotal(bool) Querier[CursorTestEntity]      { return s }
func (s *cursorPipelineStub) SetTotalLimit(uint32) Querier[CursorTestEntity]   { return s }
func (s *cursorPipelineStub) SetNeedPagination(bool) Querier[CursorTestEntity] { return s }
func (s *cursorPipelineStub) SetFields(...string) Querier[CursorTestEntity]    { return s }
func (s *cursorPipelineStub) SetBeforeQueryHook(BeforeQueryHook) Querier[CursorTestEntity] {
	return s
}
func (s *cursorPipelineStub) SetAfterQueryHook(AfterQueryHook[CursorTestEntity]) Querier[CursorTestEntity] {
	return s
}
func (s *cursorPipelineStub) SetCursorField(...string) Querier[CursorTestEntity] { return s }
func (s *cursorPipelineStub) SetCursorValue(...any) Querier[CursorTestEntity]    { return s }
func (s *cursorPipelineStub) QueryList(context.Context) (*core.ListResult[CursorTestEntity], error) {
	return nil, nil
}
func (s *cursorPipelineStub) QueryCursor(context.Context) iter.Seq2[*CursorTestEntity, error] {
	return nil
}
func (s *cursorPipelineStub) QueryPage(context.Context) (*core.CursorPageResult[CursorTestEntity], error) {
	return nil, nil
}
func (s *cursorPipelineStub) Explain(context.Context) (string, error) { return "", nil }

// bareCursorPipelineStub 实现 Querier 与 middlewareProvider，但不实现 CursorValueOverlayer，
// 用于验证自定义 Querier 未接入批次游标覆盖时的静默降级行为。
type bareCursorPipelineStub struct {
	meta        core.QueryMeta
	middlewares []Middleware[CursorTestEntity]
}

var _ Querier[CursorTestEntity] = (*bareCursorPipelineStub)(nil)

func (s *bareCursorPipelineStub) GetQueryMeta() core.QueryMeta { return s.meta }
func (s *bareCursorPipelineStub) getMiddlewares() []Middleware[CursorTestEntity] {
	return s.middlewares
}
func (s *bareCursorPipelineStub) getQuerierRef() Querier[CursorTestEntity] { return s }
func (s *bareCursorPipelineStub) getBeforeHook() BeforeQueryHook           { return nil }
func (s *bareCursorPipelineStub) getAfterHook() AfterQueryHook[CursorTestEntity] {
	return nil
}
func (s *bareCursorPipelineStub) setStartTime(time.Time) {}

func (s *bareCursorPipelineStub) Use(Middleware[CursorTestEntity]) Querier[CursorTestEntity] {
	return s
}
func (s *bareCursorPipelineStub) SetStart(uint32) Querier[CursorTestEntity]        { return s }
func (s *bareCursorPipelineStub) SetLimit(uint32) Querier[CursorTestEntity]        { return s }
func (s *bareCursorPipelineStub) SetNeedTotal(bool) Querier[CursorTestEntity]      { return s }
func (s *bareCursorPipelineStub) SetTotalLimit(uint32) Querier[CursorTestEntity]   { return s }
func (s *bareCursorPipelineStub) SetNeedPagination(bool) Querier[CursorTestEntity] { return s }
func (s *bareCursorPipelineStub) SetFields(...string) Querier[CursorTestEntity]    { return s }
func (s *bareCursorPipelineStub) SetBeforeQueryHook(BeforeQueryHook) Querier[CursorTestEntity] {
	return s
}
func (s *bareCursorPipelineStub) SetAfterQueryHook(AfterQueryHook[CursorTestEntity]) Querier[CursorTestEntity] {
	return s
}
func (s *bareCursorPipelineStub) SetCursorField(...string) Querier[CursorTestEntity] { return s }
func (s *bareCursorPipelineStub) SetCursorValue(...any) Querier[CursorTestEntity]    { return s }
func (s *bareCursorPipelineStub) QueryList(context.Context) (*core.ListResult[CursorTestEntity], error) {
	return nil, nil
}
func (s *bareCursorPipelineStub) QueryCursor(context.Context) iter.Seq2[*CursorTestEntity, error] {
	return nil
}
func (s *bareCursorPipelineStub) QueryPage(context.Context) (*core.CursorPageResult[CursorTestEntity], error) {
	return nil, nil
}
func (s *bareCursorPipelineStub) Explain(context.Context) (string, error) { return "", nil }

// TestOpenCursorSilentlyDegradesWithoutOverlay 验证自定义 Querier 未实现 CursorValueOverlayer 时，
// OpenCursor 仍可正常迭代（静默降级），中间件观察到的 CursorValues 不随批次推进被注入。
func TestOpenCursorSilentlyDegradesWithoutOverlay(t *testing.T) {
	observed := make([][]any, 0, 2)
	stub := &bareCursorPipelineStub{
		meta: core.QueryMeta{
			DataSource:    core.Gorm,
			Limit:         2,
			IsCursorQuery: true,
			CursorFields:  []string{"id"},
		},
		middlewares: []Middleware[CursorTestEntity]{
			func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				observed = append(observed, append([]any(nil), q.GetQueryMeta().CursorValues...))
				return next(ctx)
			},
		},
	}

	mc := newMiddlewareContext[CursorTestEntity](stub)
	cur := mc.openCursor(context.Background(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		if !first {
			return nil, nil, 0, false, nil // 第二批空，终止迭代
		}
		return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 0, false, nil
	}, nil)
	defer func() { _ = cur.Close() }()

	seen := 0
	for cur.Next() {
		_ = cur.Item()
		seen++
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if seen != 2 {
		t.Fatalf("expected 2 items, got %d", seen)
	}
	if len(observed) != 2 {
		t.Fatalf("expected 2 middleware observations, got %d", len(observed))
	}
	for i, cv := range observed {
		if cv != nil {
			t.Fatalf("batch %d: expected nil CursorValues without overlay, got %v", i, cv)
		}
	}
}

// TestOpenCursorPropagatesPreciseHasMore 验证游标批次的 CursorPageResult.HasMore
// 来自 cursorQueryFn 的精确 more，而非 len(batch)>=batchSize 启发式。
// 构造恰好返回 batchSize 条但 more=false 的场景，区分新旧实现。
func TestOpenCursorPropagatesPreciseHasMore(t *testing.T) {
	var observedHasMore []bool
	stub := &cursorPipelineStub{
		meta: core.QueryMeta{
			DataSource:    core.Gorm,
			Limit:         2,
			IsCursorQuery: true,
			CursorFields:  []string{"id"},
			// NeedPagination 为零值 false：多批次迭代，首批满批后还会进入第二批
		},
		middlewares: []Middleware[CursorTestEntity]{
			func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				result, err := next(ctx)
				if result != nil {
					observedHasMore = append(observedHasMore, result.GetHasMore())
				}
				return result, err
			},
		},
	}

	mc := newMiddlewareContext[CursorTestEntity](stub)
	cur := mc.openCursor(context.Background(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
		if !first {
			return nil, nil, 0, false, nil // 第二批空，终止迭代
		}
		// 首批恰好返回 batchSize 条，但 more=false（无更多数据）
		return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 0, false, nil
	}, nil)
	defer func() { _ = cur.Close() }()

	for cur.Next() {
		_ = cur.Item()
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(observedHasMore) == 0 {
		t.Fatal("middleware did not observe a result")
	}
	if observedHasMore[0] {
		t.Fatalf("expected first batch HasMore=false (precise more from fetchBatch), got %v", observedHasMore)
	}
}

// TestCursor_EmptyNonNilNextCursorReturnsError 验证满批返回空切片 []any{} 时
// 消费完本批后立即返回 ErrFetchBatchCursorMissing，避免下一批退化为无游标查询导致死循环。
func TestCursor_EmptyNonNilNextCursorReturnsError(t *testing.T) {
	calls := 0
	cur := newTestCursor[CursorTestEntity](
		context.Background(),
		2,
		nil,
		false,
		false,
		func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			calls++
			if calls > 1 {
				t.Fatal("should not issue second batch when nextCursorValues is empty")
			}
			return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{}, 0, false, nil
		},
	)
	defer func() { _ = cur.Close() }()

	var gotItems int
	for cur.NextBatch() {
		gotItems += len(cur.Batch())
	}
	if gotItems != 2 {
		t.Fatalf("expected first batch 2 items before error, got %d", gotItems)
	}
	if !errors.Is(cur.Err(), ErrFetchBatchCursorMissing) {
		t.Fatalf("expected ErrFetchBatchCursorMissing, got %v", cur.Err())
	}
}

// TestQueryCursor_LazyDoesNotPolluteBuilderWhenUniterated 验证仅调用 QueryCursor
// 但未开始迭代时，不修改构建器状态，也不触发 Before/AfterQueryHook。
func TestQueryCursor_LazyDoesNotPolluteBuilderWhenUniterated(t *testing.T) {
	var beforeCalls, afterCalls int
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
	b := NewGormBuilder[CursorTestEntity](data)
	b.SetLimit(2).
		SetNeedPagination(false).
		SetBeforeQueryHook(func(ctx context.Context) context.Context {
			beforeCalls++
			return ctx
		}).
		SetAfterQueryHook(func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
			afterCalls++
		})

	_ = b.QueryCursor(context.Background())

	if beforeCalls != 0 || afterCalls != 0 {
		t.Fatalf("uniterated cursor seq must not trigger hooks, got before=%d after=%d", beforeCalls, afterCalls)
	}
	meta := b.GetQueryMeta()
	if meta.IsCursorQuery || meta.IsPageQuery {
		t.Fatalf("uniterated cursor seq must not pollute query mode: %+v", meta)
	}
	if len(meta.CursorFields) != 0 {
		t.Fatalf("uniterated cursor seq must not inject auto cursor fields, got %v", meta.CursorFields)
	}
	if !meta.StartTime.IsZero() {
		t.Fatalf("uniterated cursor seq must not set StartTime, got %v", meta.StartTime)
	}
}

// TestQueryCursor_SafeReiteration 验证同一个 QueryCursor 返回的 iter.Seq2 可安全重复迭代，
// 每次迭代都独立触发钩子、自动注入并清理默认游标字段且正确推进游标。
func TestQueryCursor_SafeReiteration(t *testing.T) {
	ctx := context.Background()
	var beforeCalls, afterCalls int
	var seenCursors [][]any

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
			afterCalls++
		}).
		Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
			meta := q.GetQueryMeta()
			if !meta.IsCursorQuery || meta.IsPageQuery {
				t.Fatalf("unexpected query mode during iteration: %+v", meta)
			}
			if len(meta.CursorFields) != 1 || meta.CursorFields[0] != "id" {
				t.Fatalf("expected auto cursor field [id], got %v", meta.CursorFields)
			}
			seenCursors = append(seenCursors, append([]any(nil), meta.CursorValues...))
			if len(meta.CursorValues) == 0 {
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}},
					Total:            3,
					NextCursorValues: []any{uint32(2)},
				}, nil
			}
			return &core.CursorPageResult[CursorTestEntity]{
				Items:            []*CursorTestEntity{{ID: 3}},
				Total:            0,
				NextCursorValues: []any{uint32(3)},
			}, nil
		})

	seq := b.QueryCursor(ctx)

	for pass := range 2 {
		var ids []uint32
		for item, err := range seq {
			if err != nil {
				t.Fatalf("pass %d unexpected error: %v", pass+1, err)
			}
			ids = append(ids, item.ID)
		}
		if len(ids) != 3 || ids[0] != 1 || ids[1] != 2 || ids[2] != 3 {
			t.Fatalf("pass %d expected [1 2 3], got %v", pass+1, ids)
		}
		meta := b.GetQueryMeta()
		if meta.IsCursorQuery || len(meta.CursorFields) != 0 || meta.CursorValues != nil {
			t.Fatalf("pass %d expected clean builder meta after iteration, got %+v", pass+1, meta)
		}
	}

	if beforeCalls != 2 {
		t.Fatalf("expected 2 BeforeQueryHook calls across 2 passes, got %d", beforeCalls)
	}
	if afterCalls != 4 {
		t.Fatalf("expected 4 AfterQueryHook calls across 2 passes, got %d", afterCalls)
	}
	if len(seenCursors) != 4 || len(seenCursors[0]) != 0 || seenCursors[1][0] != uint32(2) || len(seenCursors[2]) != 0 || seenCursors[3][0] != uint32(2) {
		t.Fatalf("unexpected cursor progression across 2 passes: %v", seenCursors)
	}
}

// TestOpenCursor_NoMiddlewareFastPathAndAfterHookMetadata 验证无中间件快速路径下：
// 1. 游标覆盖仍会按批写入 GetQueryMeta；
// 2. AfterQueryHook 直接收到完整批次元数据（含 NextCursorValues / HasMore），且原地修改不污染下批游标；
// 3. 后续批次出错时 AfterQueryHook 能收到错误。
func TestOpenCursor_NoMiddlewareFastPathAndAfterHookMetadata(t *testing.T) {
	t.Run("full_stream_and_defensive_hook_cursor", func(t *testing.T) {
		var observedMetaCursors [][]any
		var hookHasMore []bool
		var hookTotals []int64

		stub := &cursorPipelineStub{
			meta: core.QueryMeta{Limit: 2, NeedPagination: false, NeedTotal: true, IsCursorQuery: true},
		}
		mc := &middlewareContext[CursorTestEntity]{
			querierRef: stub,
			limit:      2,
			needTotal:  true,
			afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				if err != nil {
					t.Fatalf("unexpected hook error: %v", err)
				}
				hookHasMore = append(hookHasMore, result.GetHasMore())
				hookTotals = append(hookTotals, result.GetTotal())
				if cv := result.GetNextCursorValues(); len(cv) > 0 {
					cv[0] = uint32(888)
				}
			},
		}

		cur := mc.openCursor(context.Background(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			observedMetaCursors = append(observedMetaCursors, append([]any(nil), stub.GetQueryMeta().CursorValues...))
			if first {
				return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 5, true, nil
			}
			return []*CursorTestEntity{{ID: 3}}, []any{uint32(3)}, 0, false, nil
		}, nil)
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ids) != 3 {
			t.Fatalf("expected 3 items, got %v", ids)
		}
		if len(observedMetaCursors) != 2 || len(observedMetaCursors[0]) != 0 || observedMetaCursors[1][0] != uint32(2) {
			t.Fatalf("expected overlay cursor progression [[] [2]], got %v", observedMetaCursors)
		}
		if len(hookHasMore) != 2 || !hookHasMore[0] || hookHasMore[1] {
			t.Fatalf("expected hook HasMore [true false], got %v", hookHasMore)
		}
		if len(hookTotals) != 2 || hookTotals[0] != 5 || hookTotals[1] != 5 {
			t.Fatalf("expected hook totals [5 5], got %v", hookTotals)
		}
	})

	t.Run("error_on_second_batch_notifies_after_hook", func(t *testing.T) {
		boom := errors.New("batch 2 failed")
		var hookErrs []error
		stub := &cursorPipelineStub{meta: core.QueryMeta{Limit: 2, IsCursorQuery: true}}
		mc := &middlewareContext[CursorTestEntity]{
			querierRef: stub,
			limit:      2,
			afterHook: func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				if result == nil {
					t.Fatal("AfterQueryHook should always receive non-nil Result")
				}
				hookErrs = append(hookErrs, err)
			},
		}

		cur := mc.openCursor(context.Background(), func(ctx context.Context, cv []any, first bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			if first {
				return []*CursorTestEntity{{ID: 1}, {ID: 2}}, []any{uint32(2)}, 0, false, nil
			}
			return nil, nil, 0, false, boom
		}, nil)
		defer func() { _ = cur.Close() }()

		for cur.Next() {
		}
		if !errors.Is(cur.Err(), boom) {
			t.Fatalf("expected error %v, got %v", boom, cur.Err())
		}
		if len(hookErrs) != 2 || hookErrs[0] != nil || !errors.Is(hookErrs[1], boom) {
			t.Fatalf("expected hook errors [nil boom], got %v", hookErrs)
		}
	})
}

// TestQueryCursor_EarlyBreakAndPullStopCloseElasticSearchPIT 验证 ES 游标迭代器在
// 提前 break、未迭代以及 iter.Pull2 stop 场景下均正确管理 PIT。
func TestQueryCursor_EarlyBreakAndPullStopCloseElasticSearchPIT(t *testing.T) {
	newMockES := func(t *testing.T) (*ElasticSearchBuilder[CursorTestEntity], *int, *int) {
		t.Helper()
		var openCount, closeCount int
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_pit"):
					openCount++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"id":"pit-stream-1"}`)),
					}, nil
				case r.Method == http.MethodDelete && r.URL.Path == "/_pit":
					closeCount++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"succeeded":true,"num_freed":1}`)),
					}, nil
				case strings.HasSuffix(r.URL.Path, "/_count"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"count":4}`)),
					}, nil
				case strings.HasSuffix(r.URL.Path, "/_search"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{
							"pit_id": "pit-stream-1",
							"hits": {
								"total": {"value": 4, "relation": "eq"},
								"hits": [
									{"_source": {"id": 1, "name": "A"}, "sort": [1, 0]},
									{"_source": {"id": 2, "name": "B"}, "sort": [2, 1]}
								]
							}
						}`)),
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}
			}),
		}
		client, err := elastic.NewSimpleClient(
			elastic.SetURL("http://es.local"),
			elastic.SetHttpClient(httpClient),
		)
		if err != nil {
			t.Fatalf("create simple elastic client: %v", err)
		}
		b := NewElasticSearchBuilder[CursorTestEntity](
			NewDBProxyWithAdapters(NewElasticSearchAdapter(client)),
			"users",
		)
		b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)
		return b, &openCount, &closeCount
	}

	t.Run("uniterated_opens_no_pit", func(t *testing.T) {
		b, openCount, closeCount := newMockES(t)
		_ = b.QueryCursor(context.Background())
		if *openCount != 0 || *closeCount != 0 {
			t.Fatalf("uniterated seq should not open/close PIT, got open=%d close=%d", *openCount, *closeCount)
		}
	})

	t.Run("item_break_closes_pit", func(t *testing.T) {
		b, openCount, closeCount := newMockES(t)
		for item, err := range b.QueryCursor(context.Background()) {
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if item.ID != 1 {
				t.Fatalf("expected item ID 1, got %d", item.ID)
			}
			break
		}
		if *openCount != 1 || *closeCount != 1 || b.cursorPitID != "" {
			t.Fatalf("expected 1 open and 1 close on break, got open=%d close=%d pit=%q", *openCount, *closeCount, b.cursorPitID)
		}
		if b.GetQueryMeta().IsCursorQuery {
			t.Fatal("expected IsCursorQuery to be reset after break")
		}
	})

	t.Run("iter_pull2_stop_closes_pit", func(t *testing.T) {
		b, openCount, closeCount := newMockES(t)
		next, stop := iter.Pull2(b.QueryCursor(context.Background()))
		item, err, ok := next()
		if !ok || err != nil || item == nil || item.ID != 1 {
			t.Fatalf("expected first item ID 1, got item=%v err=%v ok=%v", item, err, ok)
		}
		stop()
		if *openCount != 1 || *closeCount != 1 || b.cursorPitID != "" {
			t.Fatalf("expected iter.Pull2 stop() to close PIT, got open=%d close=%d pit=%q", *openCount, *closeCount, b.cursorPitID)
		}
	})
}

func TestOpenCursor_ItemIterationMetadataAndLifecycle(t *testing.T) {
	ctx := context.Background()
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
			if err != nil {
				t.Fatalf("unexpected hook error: %v", err)
			}
			afterCalls++
			hookHasMore = append(hookHasMore, result.GetHasMore())
		}).
		Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
			meta := q.GetQueryMeta()
			if !meta.IsCursorQuery || meta.IsPageQuery {
				t.Fatalf("unexpected query mode during OpenCursor iteration: %+v", meta)
			}
			if len(meta.CursorFields) != 1 || meta.CursorFields[0] != "id" {
				t.Fatalf("expected auto cursor field [id], got %v", meta.CursorFields)
			}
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

	cur, err := b.OpenCursor(ctx)
	if err != nil {
		t.Fatalf("OpenCursor unexpected error: %v", err)
	}
	defer func() {
		if err := cur.Close(); err != nil {
			t.Fatalf("Close unexpected error: %v", err)
		}
	}()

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
		// 原地修改 CursorValues 返回值不应影响内部游标推进
		cv := cur.CursorValues()
		if len(cv) == 0 {
			t.Fatal("expected non-empty CursorValues()")
		}
		cv[0] = uint32(999)
		ids = append(ids, item.ID)
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected cursor error: %v", err)
	}

	if !reflect.DeepEqual(ids, []uint32{1, 2, 3}) {
		t.Fatalf("expected ids [1 2 3], got %v", ids)
	}
	// 自然结束时即自动释放并还原构建器状态，同时保留 Total 与末批 CursorValues 供断点记录
	if cur.Item() != nil || cur.Batch() != nil {
		t.Fatal("expected Item() and Batch() to be nil after EOF")
	}
	if cur.Total() != 3 {
		t.Fatalf("expected Total()=3 preserved after EOF, got %d", cur.Total())
	}
	if got := cur.CursorValues(); !reflect.DeepEqual(got, []any{uint32(3)}) {
		t.Fatalf("expected high-water mark CursorValues=[3] after EOF, got %v", got)
	}
	if meta := b.GetQueryMeta(); meta.IsCursorQuery || len(meta.CursorFields) != 0 || meta.CursorValues != nil {
		t.Fatalf("expected builder meta restored immediately at EOF, got %+v", meta)
	}
	if afterCalls != 2 || !reflect.DeepEqual(hookHasMore, []bool{true, false}) {
		t.Fatalf("expected 2 AfterQueryHook calls with HasMore [true false], got calls=%d hasMore=%v", afterCalls, hookHasMore)
	}
	if len(seenCursors) != 2 || len(seenCursors[1]) != 1 || seenCursors[1][0] != uint32(2) {
		t.Fatalf("expected cursor progression [[] [2]], got %v", seenCursors)
	}

	// EOF 后再次调用 Next/NextBatch 均直接返回 false 且不再触发查询
	if cur.Next() || cur.NextBatch() {
		t.Fatal("expected Next/NextBatch to return false after EOF")
	}
	if len(seenCursors) != 2 {
		t.Fatalf("expected no extra fetches after EOF, got %d", len(seenCursors))
	}
	// Close 幂等
	if err := cur.Close(); err != nil {
		t.Fatalf("first Close unexpected error: %v", err)
	}
	if err := cur.Close(); err != nil {
		t.Fatalf("second Close unexpected error: %v", err)
	}
}

func TestOpenCursor_BatchIterationAndMixedNextModes(t *testing.T) {
	ctx := context.Background()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	newBuilder := func() *GormBuilder[CursorTestEntity] {
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").
			SetLimit(3).
			SetNeedPagination(false).
			SetNeedTotal(true).
			Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				if len(q.GetQueryMeta().CursorValues) == 0 {
					return &core.CursorPageResult[CursorTestEntity]{
						Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}, {ID: 3}},
						Total:            5,
						NextCursorValues: []any{uint32(3)},
					}, nil
				}
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 4}, {ID: 5}},
					Total:            0,
					NextCursorValues: []any{uint32(5)},
				}, nil
			})
		return b
	}

	t.Run("pure_NextBatch", func(t *testing.T) {
		cur, err := newBuilder().OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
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
		if err := cur.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(batchLens, []int{3, 2}) {
			t.Fatalf("expected batch sizes [3 2], got %v", batchLens)
		}
		if !reflect.DeepEqual(checkpoints, []any{uint32(3), uint32(5)}) {
			t.Fatalf("expected checkpoints [3 5], got %v", checkpoints)
		}
	})

	t.Run("mixed_Next_then_NextBatch_then_Next_loses_no_items", func(t *testing.T) {
		cur, err := newBuilder().OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		defer func() { _ = cur.Close() }()

		var got []uint32

		// 逐条取第 1 条（ID=1），本批还剩 [2, 3]
		if !cur.Next() || cur.Item().ID != 1 {
			t.Fatalf("expected first Next() ID=1, got %v", cur.Item())
		}
		got = append(got, cur.Item().ID)

		// 切到 NextBatch()：应先交出本批剩余 [2, 3]，不丢数据
		if !cur.NextBatch() {
			t.Fatal("expected NextBatch() to yield remaining tail of batch 1")
		}
		for _, item := range cur.Batch() {
			got = append(got, item.ID)
		}
		if !reflect.DeepEqual(got, []uint32{1, 2, 3}) {
			t.Fatalf("expected [1 2 3] after draining batch 1 tail, got %v", got)
		}

		// 再切回 Next()：自动拉取第 2 批 [4, 5]
		for cur.Next() {
			got = append(got, cur.Item().ID)
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(got, []uint32{1, 2, 3, 4, 5}) {
			t.Fatalf("expected complete [1 2 3 4 5], got %v", got)
		}
	})

	t.Run("singleBatch_mode_stops_after_first_batch", func(t *testing.T) {
		var fetches int
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").
			SetLimit(2).
			SetNeedPagination(true).
			Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				fetches++
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}},
					NextCursorValues: []any{uint32(2)},
				}, nil
			})

		cur, err := b.OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		defer func() { _ = cur.Close() }()

		var count int
		for cur.Next() {
			count++
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if count != 2 || fetches != 1 {
			t.Fatalf("expected 2 items in 1 fetch, got count=%d fetches=%d", count, fetches)
		}
	})
}

func TestOpenCursor_TwoCursorLockstepMergeJoin(t *testing.T) {
	ctx := context.Background()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	makeCursor := func(pages [][]*CursorTestEntity) *Cursor[CursorTestEntity] {
		idx := 0
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").SetLimit(2).SetNeedPagination(false).Use(
			func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				if idx >= len(pages) {
					return &core.CursorPageResult[CursorTestEntity]{}, nil
				}
				items := pages[idx]
				idx++
				var nextCV []any
				if len(items) > 0 {
					nextCV = []any{items[len(items)-1].ID}
				}
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            items,
					NextCursorValues: nextCV,
				}, nil
			},
		)
		cur, err := b.OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		return cur
	}

	curA := makeCursor([][]*CursorTestEntity{
		{{ID: 1}, {ID: 3}},
		{{ID: 5}},
	})
	defer func() { _ = curA.Close() }()

	curB := makeCursor([][]*CursorTestEntity{
		{{ID: 2}, {ID: 3}},
		{{ID: 4}, {ID: 5}},
	})
	defer func() { _ = curB.Close() }()

	// 双游标归并求交集（Push iter.Seq2 无法直接做到）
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
	if err := errors.Join(curA.Err(), curB.Err()); err != nil {
		t.Fatalf("unexpected merge error: %v", err)
	}
	if !reflect.DeepEqual(common, []uint32{3, 5}) {
		t.Fatalf("expected intersection [3 5], got %v", common)
	}
}

func TestOpenCursor_ValidationEmptyErrorsAndZeroSafety(t *testing.T) {
	ctx := context.Background()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	t.Run("validation_failure_cleans_builder_state", func(t *testing.T) {
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorValue(uint32(1), uint32(2)) // 默认自动注入 1 个字段 id，与 2 个值不匹配

		cur, err := b.OpenCursor(ctx)
		if !errors.Is(err, ErrCursorMismatch) || cur != nil {
			t.Fatalf("expected ErrCursorMismatch and nil cursor, got cur=%v err=%v", cur, err)
		}
		if meta := b.GetQueryMeta(); meta.IsCursorQuery || len(meta.CursorFields) != 0 {
			t.Fatalf("validation failure must not leave dirty cursor state: %+v", meta)
		}
	})

	t.Run("before_hook_panic_cleans_builder_state", func(t *testing.T) {
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetBeforeQueryHook(func(ctx context.Context) context.Context {
			panic("before boom")
		})

		var caught any
		func() {
			defer func() { caught = recover() }()
			_, _ = b.OpenCursor(ctx)
		}()
		if caught != "before boom" {
			t.Fatalf("expected panic before boom, got %v", caught)
		}
		if meta := b.GetQueryMeta(); meta.IsCursorQuery || len(meta.CursorFields) != 0 {
			t.Fatalf("beforeHook panic must not leave dirty cursor state: %+v", meta)
		}
	})

	t.Run("close_without_next_skips_after_hook_and_fetches", func(t *testing.T) {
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

		cur, err := b.OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("Close error: %v", err)
		}
		if fetches != 0 || afterCalls != 0 {
			t.Fatalf("expected 0 fetches and 0 afterHooks when closed immediately, got fetches=%d after=%d", fetches, afterCalls)
		}
		if cur.Next() || cur.NextBatch() {
			t.Fatal("closed cursor must return false on Next/NextBatch")
		}
	})

	t.Run("empty_result_fires_after_hook_once", func(t *testing.T) {
		var afterCalls int
		b := NewGormBuilder[CursorTestEntity](data)
		b.SetCursorField("id").
			SetAfterQueryHook(func(ctx context.Context, result core.Result[CursorTestEntity], err error) {
				if err != nil {
					t.Fatalf("unexpected hook error: %v", err)
				}
				afterCalls++
			}).
			Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				return &core.CursorPageResult[CursorTestEntity]{}, nil
			})

		cur, err := b.OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		defer func() { _ = cur.Close() }()

		if cur.Next() {
			t.Fatal("expected empty cursor Next()=false")
		}
		if cur.Err() != nil {
			t.Fatalf("expected nil error on empty result, got %v", cur.Err())
		}
		if afterCalls != 1 {
			t.Fatalf("expected 1 AfterQueryHook call on empty result, got %d", afterCalls)
		}
	})

	t.Run("context_cancellation_and_missing_cursor_errors", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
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
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		defer func() { _ = cur.Close() }()

		if !cur.Next() || !cur.Next() {
			t.Fatal("expected 2 items in first batch")
		}
		cancel()
		if cur.Next() {
			t.Fatal("expected Next()=false after context cancel")
		}
		if !errors.Is(cur.Err(), context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", cur.Err())
		}

		// 满批未返回 nextCursorValues（空切片）时，消费完第一批后触发 ErrFetchBatchCursorMissing
		b2 := NewGormBuilder[CursorTestEntity](data)
		b2.SetCursorField("id").SetLimit(2).SetNeedPagination(false).Use(
			func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}},
					NextCursorValues: []any{},
				}, nil
			},
		)
		cur2, err := b2.OpenCursor(ctx)
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		defer func() { _ = cur2.Close() }()

		var count int
		for cur2.Next() {
			count++
		}
		if count != 2 || !errors.Is(cur2.Err(), ErrFetchBatchCursorMissing) {
			t.Fatalf("expected 2 items then ErrFetchBatchCursorMissing, got count=%d err=%v", count, cur2.Err())
		}
	})

	t.Run("nil_and_zero_cursor_safe", func(t *testing.T) {
		var nilCur *Cursor[CursorTestEntity]
		if nilCur.Next() || nilCur.NextBatch() || nilCur.Item() != nil || nilCur.Batch() != nil ||
			nilCur.Total() != 0 || nilCur.CursorValues() != nil || nilCur.Err() != nil || nilCur.Close() != nil {
			t.Fatal("nil Cursor methods must be safe no-ops")
		}

		var zeroCur Cursor[CursorTestEntity]
		if zeroCur.Next() || zeroCur.NextBatch() || zeroCur.Item() != nil || zeroCur.Batch() != nil ||
			zeroCur.Total() != 0 || zeroCur.CursorValues() != nil || zeroCur.Err() != nil || zeroCur.Close() != nil {
			t.Fatal("zero-value Cursor methods must be safe no-ops")
		}
	})
}

func TestOpenCursor_ElasticSearchPITLifecycle(t *testing.T) {
	newMockES := func(t *testing.T, closeStatus int) (*ElasticSearchBuilder[CursorTestEntity], *int, *int) {
		t.Helper()
		var openCount, closeCount, searchCount int
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_pit"):
					openCount++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"id":"pit-pull-1"}`)),
					}, nil
				case r.Method == http.MethodDelete && r.URL.Path == "/_pit":
					closeCount++
					body := `{"succeeded":true,"num_freed":1}`
					if closeStatus != http.StatusOK {
						body = `{"error":{"type":"resource_not_found_exception","reason":"pit close failed"},"status":500}`
					}
					return &http.Response{
						StatusCode: closeStatus,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				case strings.HasSuffix(r.URL.Path, "/_count"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"count":3}`)),
					}, nil
				case strings.HasSuffix(r.URL.Path, "/_search"):
					searchCount++
					if searchCount == 1 {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{
								"pit_id": "pit-pull-1",
								"hits": {
									"total": {"value": 3, "relation": "eq"},
									"hits": [
										{"_source": {"id": 1, "name": "A"}, "sort": [1, 0]},
										{"_source": {"id": 2, "name": "B"}, "sort": [2, 1]}
									]
								}
							}`)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{
							"pit_id": "pit-pull-1",
							"hits": {
								"total": {"value": 3, "relation": "eq"},
								"hits": [
									{"_source": {"id": 3, "name": "C"}, "sort": [3, 2]}
								]
							}
						}`)),
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}
			}),
		}
		client, err := elastic.NewSimpleClient(
			elastic.SetURL("http://es.local"),
			elastic.SetHttpClient(httpClient),
		)
		if err != nil {
			t.Fatalf("create simple elastic client: %v", err)
		}
		b := NewElasticSearchBuilder[CursorTestEntity](
			NewDBProxyWithAdapters(NewElasticSearchAdapter(client)),
			"users",
		)
		b.SetCursorField("id").SetLimit(2).SetNeedPagination(false)
		return b, &openCount, &closeCount
	}

	t.Run("close_before_next_opens_no_pit", func(t *testing.T) {
		b, openCount, closeCount := newMockES(t, http.StatusOK)
		cur, err := b.OpenCursor(context.Background())
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("Close error: %v", err)
		}
		if *openCount != 0 || *closeCount != 0 {
			t.Fatalf("expected 0 open/close PIT when never pulled, got open=%d close=%d", *openCount, *closeCount)
		}
	})

	t.Run("early_close_releases_pit", func(t *testing.T) {
		b, openCount, closeCount := newMockES(t, http.StatusOK)
		cur, err := b.OpenCursor(context.Background())
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		if !cur.Next() || cur.Item().ID != 1 {
			t.Fatalf("expected first item ID 1, got %v", cur.Item())
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("Close error: %v", err)
		}
		if *openCount != 1 || *closeCount != 1 || b.cursorPitID != "" {
			t.Fatalf("expected 1 open and 1 close on early Close, got open=%d close=%d pit=%q", *openCount, *closeCount, b.cursorPitID)
		}
		if b.GetQueryMeta().IsCursorQuery {
			t.Fatal("expected IsCursorQuery reset after Close")
		}
	})

	t.Run("full_iteration_auto_releases_pit_and_close_reports_error", func(t *testing.T) {
		b, openCount, closeCount := newMockES(t, http.StatusInternalServerError)
		cur, err := b.OpenCursor(context.Background())
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		if cur.Err() != nil {
			t.Fatalf("unexpected iteration err: %v", cur.Err())
		}
		if !reflect.DeepEqual(ids, []uint32{1, 2, 3}) {
			t.Fatalf("expected [1 2 3], got %v", ids)
		}
		// 自然结束时即已自动关闭 PIT，不依赖调用方显式 Close
		if *openCount != 1 || *closeCount != 1 || b.cursorPitID != "" {
			t.Fatalf("expected auto-close PIT at EOF, got open=%d close=%d pit=%q", *openCount, *closeCount, b.cursorPitID)
		}
		// 显式 Close 返回底层关闭错误且不重复请求 DELETE /_pit
		if err := cur.Close(); err == nil {
			t.Fatal("expected Close() to surface PIT close error")
		}
		if *closeCount != 1 {
			t.Fatalf("expected Close() not to call DELETE /_pit twice, got %d", *closeCount)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("second Close() must be idempotent nil, got %v", err)
		}
	})

	t.Run("default_shard_doc_with_need_pagination_enables_pit", func(t *testing.T) {
		var openCount, closeCount, searchCount int
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_pit"):
					openCount++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"id":"pit-default-shard-doc"}`)),
					}, nil
				case r.Method == http.MethodDelete && r.URL.Path == "/_pit":
					closeCount++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"succeeded":true,"num_freed":1}`)),
					}, nil
				case strings.HasSuffix(r.URL.Path, "/_count"):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"count":2}`)),
					}, nil
				case strings.HasSuffix(r.URL.Path, "/_search"):
					searchCount++
					bodyBytes, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatalf("read search body: %v", err)
					}
					bodyStr := string(bodyBytes)
					// 模拟真实 ES 语义：含 _shard_doc 排序时必须在 PIT 上下文中查询，不能直接搜索引
					if !strings.Contains(bodyStr, `"_shard_doc"`) {
						t.Fatalf("expected auto-injected _shard_doc sort, got body: %s", bodyStr)
					}
					if !strings.Contains(bodyStr, `"pit"`) || r.URL.Path != "/_search" {
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"parsing_exception","reason":"[_shard_doc] sort is only supported when searching with a point in time"},"status":400}`)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{
							"pit_id": "pit-default-shard-doc",
							"hits": {
								"total": {"value": 2, "relation": "eq"},
								"hits": [
									{"_source": {"id": 1, "name": "A"}, "sort": [0]},
									{"_source": {"id": 2, "name": "B"}, "sort": [1]}
								]
							}
						}`)),
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}
			}),
		}
		client, err := elastic.NewSimpleClient(
			elastic.SetURL("http://es.local"),
			elastic.SetHttpClient(httpClient),
		)
		if err != nil {
			t.Fatalf("create simple elastic client: %v", err)
		}

		// 不显式调用 SetCursorField，且沿用默认 NeedPagination=true
		b := NewElasticSearchBuilder[CursorTestEntity](
			NewDBProxyWithAdapters(NewElasticSearchAdapter(client)),
			"users",
		)
		b.SetLimit(2)

		cur, err := b.OpenCursor(context.Background())
		if err != nil {
			t.Fatalf("OpenCursor error: %v", err)
		}
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.Next() {
			ids = append(ids, cur.Item().ID)
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("unexpected cursor error: %v", err)
		}
		if !reflect.DeepEqual(ids, []uint32{1, 2}) {
			t.Fatalf("expected [1 2], got %v", ids)
		}
		if openCount != 1 || searchCount != 1 || closeCount != 1 || b.cursorPitID != "" {
			t.Fatalf("expected PIT lifecycle open=1 search=1 close=1 pit='', got open=%d search=%d close=%d pit=%q", openCount, searchCount, closeCount, b.cursorPitID)
		}
	})
}

func TestListOpenCursor(t *testing.T) {
	ctx := context.Background()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	t.Run("streams_with_isolated_builder_and_refreshes_meta", func(t *testing.T) {
		baseBuilder := NewGormBuilder[TestEntity](data)
		list := NewList[TestEntity]()
		list.SetQuerier(baseBuilder)
		list.Use(func(
			ctx context.Context,
			b Querier[TestEntity],
			next func(context.Context) (core.Result[TestEntity], error),
		) (core.Result[TestEntity], error) {
			if len(b.GetQueryMeta().CursorValues) == 0 {
				return &core.CursorPageResult[TestEntity]{
					Items:            []*TestEntity{{ID: 1, Name: "A"}, {ID: 2, Name: "B"}},
					Total:            3,
					NextCursorValues: []any{uint32(2)},
				}, nil
			}
			return &core.CursorPageResult[TestEntity]{
				Items:            []*TestEntity{{ID: 3, Name: "C"}},
				Total:            0,
				NextCursorValues: []any{uint32(3)},
			}, nil
		})

		cur, err := list.OpenCursor(
			ctx,
			WithCursorField("id"),
			WithLimit(2),
			WithNeedPagination(false),
			WithNeedTotal(true),
		)
		if err != nil {
			t.Fatalf("List.OpenCursor error: %v", err)
		}
		defer func() { _ = cur.Close() }()

		var ids []uint32
		for cur.NextBatch() {
			for _, item := range cur.Batch() {
				ids = append(ids, item.ID)
			}
			_ = list.GetQueryMeta()
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("unexpected cursor error: %v", err)
		}
		if !reflect.DeepEqual(ids, []uint32{1, 2, 3}) {
			t.Fatalf("expected [1 2 3], got %v", ids)
		}
		if cur.Total() != 3 {
			t.Fatalf("expected Total=3, got %d", cur.Total())
		}
		if baseBuilder.GetQueryMeta().IsCursorQuery || len(baseBuilder.builder.middlewares) != 0 {
			t.Fatalf("injected base builder must stay isolated, got meta=%+v", baseBuilder.GetQueryMeta())
		}
		if list.GetQueryMeta().StartTime.IsZero() {
			t.Fatal("expected List.GetQueryMeta() to record StartTime")
		}
	})

	t.Run("unsupported_datasource_returns_ErrDataSourceInvalid", func(t *testing.T) {
		list := NewList[TestEntity]()
		list.SetDataSource(core.DataSource(99))

		cur, err := list.OpenCursor(ctx, WithCursorField("id"), WithData(&core.DBProxy{}))
		if cur != nil || !errors.Is(err, ErrDataSourceInvalid) {
			t.Fatalf("expected nil cursor and ErrDataSourceInvalid, got cur=%v err=%v", cur, err)
		}
	})

	t.Run("querier_without_CursorOpener_returns_ErrCursorOpenerNotSupported", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		list := NewList[TestEntity]()
		list.SetQuerier(NewMockQuerier[TestEntity](ctrl))

		cur, err := list.OpenCursor(ctx, WithCursorField("id"))
		if cur != nil || !errors.Is(err, ErrCursorOpenerNotSupported) {
			t.Fatalf("expected nil cursor and ErrCursorOpenerNotSupported, got cur=%v err=%v", cur, err)
		}
	})

	t.Run("recovers_open_panic_and_pull_panic", func(t *testing.T) {
		// 打开阶段 panic（BeforeQueryHook）
		list1 := NewListWithData[TestEntity](Gorm, data)
		list1.SetBeforeQueryHook(func(ctx context.Context) context.Context {
			panic("open hook exploded")
		})
		cur1, err := list1.OpenCursor(ctx, WithCursorField("id"))
		if cur1 != nil || err == nil || !strings.Contains(err.Error(), "open cursor panic recovered") || !strings.Contains(err.Error(), "open hook exploded") {
			t.Fatalf("expected recovered open panic error, got cur=%v err=%v", cur1, err)
		}

		// 拉取阶段 panic（中间件）
		list2 := NewListWithData[TestEntity](Gorm, data)
		list2.Use(func(
			ctx context.Context,
			b Querier[TestEntity],
			next func(context.Context) (core.Result[TestEntity], error),
		) (core.Result[TestEntity], error) {
			panic("pull middleware exploded")
		})
		cur2, err := list2.OpenCursor(ctx, WithCursorField("id"))
		if err != nil {
			t.Fatalf("OpenCursor unexpected error: %v", err)
		}
		defer func() { _ = cur2.Close() }()

		if cur2.Next() {
			t.Fatal("expected Next()=false after middleware panic")
		}
		if cur2.Err() == nil || !strings.Contains(cur2.Err().Error(), "open cursor panic recovered") || !strings.Contains(cur2.Err().Error(), "pull middleware exploded") {
			t.Fatalf("expected recovered pull panic in cur.Err(), got %v", cur2.Err())
		}
	})
}

func TestOpenCursor_SingleActiveCursorPerBuilder(t *testing.T) {
	ctx := context.Background()
	data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))

	b := NewGormBuilder[CursorTestEntity](data)
	b.SetLimit(2).
		SetNeedPagination(false).
		Use(func(ctx context.Context, q Querier[CursorTestEntity], next func(context.Context) (core.Result[CursorTestEntity], error)) (core.Result[CursorTestEntity], error) {
			meta := q.GetQueryMeta()
			if len(meta.CursorFields) != 1 || meta.CursorFields[0] != "id" {
				t.Fatalf("expected auto cursor field [id] intact, got %v", meta.CursorFields)
			}
			if len(meta.CursorValues) == 0 {
				return &core.CursorPageResult[CursorTestEntity]{
					Items:            []*CursorTestEntity{{ID: 1}, {ID: 2}},
					NextCursorValues: []any{uint32(2)},
				}, nil
			}
			return &core.CursorPageResult[CursorTestEntity]{
				Items:            []*CursorTestEntity{{ID: 3}},
				NextCursorValues: []any{uint32(3)},
			}, nil
		})

	cur1, err := b.OpenCursor(ctx)
	if err != nil {
		t.Fatalf("first OpenCursor error: %v", err)
	}
	defer func() { _ = cur1.Close() }()

	if !cur1.Next() || cur1.Item().ID != 1 {
		t.Fatalf("expected cur1 first item ID=1, got %v", cur1.Item())
	}

	// 活动游标未关闭时，同一 builder 再次 OpenCursor 必须返回 ErrCursorAlreadyActive
	cur2, err := b.OpenCursor(ctx)
	if cur2 != nil || !errors.Is(err, ErrCursorAlreadyActive) {
		t.Fatalf("expected nil cursor and ErrCursorAlreadyActive, got cur=%v err=%v", cur2, err)
	}

	// 同一 builder 嵌套执行 QueryCursor 同样返回 ErrCursorAlreadyActive，且不破坏 cur1
	var nestedErr error
	for _, iterErr := range b.QueryCursor(ctx) {
		nestedErr = iterErr
		break
	}
	if !errors.Is(nestedErr, ErrCursorAlreadyActive) {
		t.Fatalf("expected nested QueryCursor ErrCursorAlreadyActive, got %v", nestedErr)
	}

	// 同一 builder 交错执行 QueryList / QueryPage 同样返回 ErrCursorAlreadyActive，不破坏 cur1
	if res, err := b.QueryList(ctx); res != nil || !errors.Is(err, ErrCursorAlreadyActive) {
		t.Fatalf("expected QueryList ErrCursorAlreadyActive, got res=%v err=%v", res, err)
	}
	if res, err := b.QueryPage(ctx); res != nil || !errors.Is(err, ErrCursorAlreadyActive) {
		t.Fatalf("expected QueryPage ErrCursorAlreadyActive, got res=%v err=%v", res, err)
	}

	// ES 构建器在活动游标期间同样拦截 QueryPageWithPIT
	esClient, err := elastic.NewSimpleClient(elastic.SetURL("http://es.local"))
	if err != nil {
		t.Fatalf("create simple elastic client: %v", err)
	}
	esb := NewElasticSearchBuilder[CursorTestEntity](
		NewDBProxyWithAdapters(NewElasticSearchAdapter(esClient)),
		"users",
	)
	esCur, err := esb.OpenCursor(ctx)
	if err != nil {
		t.Fatalf("es OpenCursor error: %v", err)
	}
	if res, err := esb.QueryPageWithPIT(ctx); res != nil || !errors.Is(err, ErrCursorAlreadyActive) {
		t.Fatalf("expected QueryPageWithPIT ErrCursorAlreadyActive, got res=%v err=%v", res, err)
	}
	_ = esCur.Close()

	// 克隆出的副本不继承活动标记，可以独立打开游标
	clonedCur, err := b.Clone().OpenCursor(ctx)
	if err != nil {
		t.Fatalf("cloned builder OpenCursor unexpected error: %v", err)
	}
	_ = clonedCur.Close()

	// cur1 状态未被破坏，可完整消费剩余记录（含跨批次）
	got := []uint32{cur1.Item().ID}
	for cur1.Next() {
		got = append(got, cur1.Item().ID)
	}
	if err := cur1.Err(); err != nil {
		t.Fatalf("cur1 unexpected error: %v", err)
	}
	if !reflect.DeepEqual(got, []uint32{1, 2, 3}) {
		t.Fatalf("expected cur1 to finish [1 2 3], got %v", got)
	}

	// cur1 自然结束（已自动释放）后，同一 builder 可以再次 OpenCursor
	cur3, err := b.OpenCursor(ctx)
	if err != nil {
		t.Fatalf("reopen after EOF unexpected error: %v", err)
	}
	if err := cur3.Close(); err != nil {
		t.Fatalf("cur3 Close error: %v", err)
	}

	// 显式 Close 提前释放后，同样允许再次 OpenCursor
	cur4, err := b.OpenCursor(ctx)
	if err != nil {
		t.Fatalf("reopen after Close unexpected error: %v", err)
	}
	_ = cur4.Close()
}

func TestOpenCursor_PreservesLastCursorValuesWhenTrailingBatchHasNoCursor(t *testing.T) {
	ctx := context.Background()
	call := 0
	cur := newTestCursor[CursorTestEntity](
		ctx,
		2,
		[]any{uint32(10)},
		false,
		false,
		func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*CursorTestEntity, []any, int64, bool, error) {
			call++
			if call == 1 {
				return []*CursorTestEntity{{ID: 11}, {ID: 12}}, []any{uint32(12)}, 0, true, nil
			}
			// 尾批返回有效记录但未携带 nextCursorValues（例如 ES lastHit.Sort == nil）
			return []*CursorTestEntity{{ID: 13}}, nil, 0, false, nil
		},
	)
	defer func() { _ = cur.Close() }()

	var ids []uint32
	for cur.Next() {
		ids = append(ids, cur.Item().ID)
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(ids, []uint32{11, 12, 13}) {
		t.Fatalf("expected [11 12 13], got %v", ids)
	}
	// 尾批缺少游标值时应保留上一批的有效游标值 [12]，不被覆盖为 nil
	if got := cur.CursorValues(); !reflect.DeepEqual(got, []any{uint32(12)}) {
		t.Fatalf("expected preserved CursorValues [12], got %v", got)
	}
}

type closableOpenCursorStub struct {
	*bareCursorPipelineStub
	openFn  func(context.Context) (*Cursor[CursorTestEntity], error)
	closeFn func() error
}

func (s *closableOpenCursorStub) OpenCursor(ctx context.Context) (*Cursor[CursorTestEntity], error) {
	return s.openFn(ctx)
}

func (s *closableOpenCursorStub) Close() error {
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}

func TestListOpenCursor_ClosesIsolatedQuerierOnOpenFailure(t *testing.T) {
	const testDS core.DataSource = 201
	defer RegisterBuilder[CursorTestEntity](testDS, nil)

	t.Run("closes_on_open_error", func(t *testing.T) {
		var closeCount int
		openErr := errors.New("open backend failed")
		RegisterBuilder[CursorTestEntity](testDS, func(*core.DBProxy) Querier[CursorTestEntity] {
			return &closableOpenCursorStub{
				bareCursorPipelineStub: &bareCursorPipelineStub{meta: core.QueryMeta{DataSource: testDS}},
				openFn: func(context.Context) (*Cursor[CursorTestEntity], error) {
					return nil, openErr
				},
				closeFn: func() error {
					closeCount++
					return nil
				},
			}
		})

		list := NewListWithData[CursorTestEntity](testDS, &core.DBProxy{})
		cur, err := list.OpenCursor(context.Background(), WithCursorField("id"))
		if cur != nil || !errors.Is(err, openErr) {
			t.Fatalf("expected nil cursor and openErr, got cur=%v err=%v", cur, err)
		}
		if closeCount != 1 {
			t.Fatalf("expected isolated querier closed once on open error, got %d", closeCount)
		}
	})

	t.Run("closes_on_open_panic", func(t *testing.T) {
		var closeCount int
		RegisterBuilder[CursorTestEntity](testDS, func(*core.DBProxy) Querier[CursorTestEntity] {
			return &closableOpenCursorStub{
				bareCursorPipelineStub: &bareCursorPipelineStub{meta: core.QueryMeta{DataSource: testDS}},
				openFn: func(context.Context) (*Cursor[CursorTestEntity], error) {
					panic("open exploded")
				},
				closeFn: func() error {
					closeCount++
					return nil
				},
			}
		})

		list := NewListWithData[CursorTestEntity](testDS, &core.DBProxy{})
		cur, err := list.OpenCursor(context.Background(), WithCursorField("id"))
		if cur != nil || err == nil || !strings.Contains(err.Error(), "open exploded") {
			t.Fatalf("expected recovered panic error, got cur=%v err=%v", cur, err)
		}
		if closeCount != 1 {
			t.Fatalf("expected isolated querier closed once on open panic, got %d", closeCount)
		}
	})

	t.Run("does_not_close_early_on_open_success", func(t *testing.T) {
		var closeCount int
		RegisterBuilder[CursorTestEntity](testDS, func(*core.DBProxy) Querier[CursorTestEntity] {
			stub := &closableOpenCursorStub{
				bareCursorPipelineStub: &bareCursorPipelineStub{meta: core.QueryMeta{DataSource: testDS}},
				closeFn: func() error {
					closeCount++
					return nil
				},
			}
			stub.openFn = func(ctx context.Context) (*Cursor[CursorTestEntity], error) {
				return &Cursor[CursorTestEntity]{
					ctx:       ctx,
					batchSize: 1,
					idx:       -1,
					fetchBatch: func(context.Context, []any, bool) ([]*CursorTestEntity, []any, int64, bool, error) {
						return nil, nil, 0, false, nil
					},
					onClose: stub.Close,
				}, nil
			}
			return stub
		})

		list := NewListWithData[CursorTestEntity](testDS, &core.DBProxy{})
		cur, err := list.OpenCursor(context.Background(), WithCursorField("id"))
		if err != nil || cur == nil {
			t.Fatalf("expected valid cursor, got cur=%v err=%v", cur, err)
		}
		if closeCount != 0 {
			t.Fatalf("expected no premature close on successful OpenCursor, got %d", closeCount)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("Close error: %v", err)
		}
		if closeCount != 1 {
			t.Fatalf("expected close once via cur.Close(), got %d", closeCount)
		}
	})
}
