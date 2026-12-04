package builder

import (
	"context"
	"iter"
	"strings"
)

// CursorValueOverlayer 由内置构建器实现，用于 QueryCursor 每批向 GetQueryMeta 注入当前游标
// 自定义 Querier 实现该接口后，CacheMiddleware 等中间件才能按批次隔离缓存键、并在缓存命中后
// 用正确游标续查；未实现时 QueryCursor 仍可工作，但批次级缓存隔离与续查游标恢复不可用（静默降级）
type CursorValueOverlayer interface {
	OverlayCursorValues(values []any)
}

// overlayQueryCursorValues 在 Querier 上设置当前批次游标，未实现 CursorValueOverlayer 时忽略
func overlayQueryCursorValues[R any](querier Querier[R], values []any) {
	if overlayer, ok := querier.(CursorValueOverlayer); ok {
		overlayer.OverlayCursorValues(values)
	}
}

// cursorFetchBatch 游标分批获取函数类型
// 参数:
//
//	ctx: 上下文
//	cursorValues: 当前游标值（首次为 nil，后续为上一批最后一条记录的游标字段值）
//	isFirstBatch: 是否为首批次查询（用于在首批次时并行执行 Count 等操作）
//
// 返回:
//
//	[]*R: 当前批次的记录列表
//	[]any: 下一批次的游标值（由各构建器自行从数据库层面提取）
//	int64: 总数（仅首批次且 needTotal 时有效，其他情况返回 0）
//	bool: 是否还有更多数据（通过 limit+1 探测精确判断）
//	error: 错误信息
type cursorFetchBatch[R any] func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*R, []any, int64, bool, error)

// cursorSortField 表示单个游标排序字段及其方向
// Asc=true 表示升序，Asc=false 表示降序
type cursorSortField struct {
	Field string
	Asc   bool
}

// parseCursorSortFields 解析游标排序字段，支持前缀方向标记：
// - "-field" 表示降序
// - "+field" 或 "field" 表示升序
func parseCursorSortFields(rawFields []string) []cursorSortField {
	parsed := make([]cursorSortField, 0, len(rawFields))
	for _, raw := range rawFields {
		field := raw
		asc := true
		if after, ok := strings.CutPrefix(raw, "-"); ok {
			field = after
			asc = false
		} else if after, ok := strings.CutPrefix(raw, "+"); ok {
			field = after
		}
		parsed = append(parsed, cursorSortField{Field: field, Asc: asc})
	}
	return parsed
}

// isUniformCursorDirection 判断游标排序方向是否一致（全升序或全降序）
// 返回:
//
//	asc: 统一方向时的方向值（true=ASC, false=DESC）
//	ok:  是否方向一致；当字段为空时返回 false
func isUniformCursorDirection(fields []cursorSortField) (asc bool, ok bool) {
	if len(fields) == 0 {
		return true, false
	}
	first := fields[0].Asc
	for i := 1; i < len(fields); i++ {
		if fields[i].Asc != first {
			return true, false
		}
	}
	return first, true
}

// cursorBatch 游标分批循环产出的单个内部批次（值类型，避免逐条迭代时的额外堆分配）
type cursorBatch[R any] struct {
	Items            []*R
	NextCursorValues []any
	Total            int64
	HasMore          bool
	IsFirstBatch     bool
}

// buildCursorBatchIterator 构建按批次产出的游标迭代器
// 封装"检查 ctx → 分批获取 → 收集首批总数 → yield 非空批次 → 判断单批/尾批 → 更新游标"的迭代循环
// 每次迭代该 seq 都会使用独立的 cursorValues 与 isFirstBatch 状态，可安全重复迭代
// 参数:
//
//	ctx: 上下文
//	batchSize: 每批次获取的数据条数
//	initialCursorValues: 初始游标值（为 nil 时从数据集起始位置开始）
//	singleBatch: 是否只获取单批次
//	fetchBatch: 分批获取函数，由各构建器提供
//	totalPtr: 总数指针，用于接收首批次查询返回的总数（可为 nil）
func buildCursorBatchIterator[R any](
	ctx context.Context,
	batchSize int,
	initialCursorValues []any,
	singleBatch bool,
	fetchBatch cursorFetchBatch[R],
	totalPtr *int64,
) iter.Seq2[cursorBatch[R], error] {
	return func(yield func(cursorBatch[R], error) bool) {
		// 使用初始游标值（可能为 nil，表示从头开始）
		cursorValues := initialCursorValues
		isFirstBatch := true

		for {
			// 检查 context 是否已取消
			if err := ctx.Err(); err != nil {
				yield(cursorBatch[R]{}, err)
				return
			}

			// 获取一批数据
			batch, nextCursorValues, total, hasMore, err := fetchBatch(ctx, cursorValues, isFirstBatch)
			if err != nil {
				yield(cursorBatch[R]{}, err)
				return
			}

			// 首批次时收集总数
			currentFirst := isFirstBatch
			if currentFirst && totalPtr != nil {
				*totalPtr = total
			}
			isFirstBatch = false

			// 当前批次返回 0 条记录，终止迭代
			if len(batch) == 0 {
				return
			}

			if !yield(cursorBatch[R]{
				Items:            batch,
				NextCursorValues: nextCursorValues,
				Total:            total,
				HasMore:          hasMore,
				IsFirstBatch:     currentFirst,
			}, nil) {
				// 调用方通过 break 提前终止
				return
			}

			// 单批次模式，获取完即终止
			if singleBatch {
				return
			}

			// 当前批次返回的记录数小于 batchSize，已到达数据末尾
			if len(batch) < batchSize {
				return
			}

			// 更新游标值（由各构建器在 fetchBatch 中自行提取）；
			// 同时拦截 nil 与空切片 []any{}，避免下一轮退化为无游标条件导致死循环
			if len(nextCursorValues) == 0 {
				yield(cursorBatch[R]{}, ErrFetchBatchCursorMissing)
				return
			}
			cursorValues = nextCursorValues
		}
	}
}

// buildCursorIterator 构建逐条产出的游标迭代器
// 复用 buildCursorBatchIterator 的分批拉取与游标推进逻辑，将每批记录逐条 yield 给调用方
// 参数:
//
//	ctx: 上下文
//	batchSize: 每批次获取的数据条数
//	initialCursorValues: 初始游标值（为 nil 时从数据集起始位置开始）
//	singleBatch: 是否只获取单批次
//	fetchBatch: 分批获取函数，由各构建器提供
//	totalPtr: 总数指针，用于接收首批次查询返回的总数（可为 nil）
//
// 返回:
//
//	iter.Seq2[*R, error]: 迭代器类型
func buildCursorIterator[R any](
	ctx context.Context,
	batchSize int,
	initialCursorValues []any,
	singleBatch bool,
	fetchBatch cursorFetchBatch[R],
	totalPtr *int64,
) iter.Seq2[*R, error] {
	batchSeq := buildCursorBatchIterator[R](ctx, batchSize, initialCursorValues, singleBatch, fetchBatch, totalPtr)
	return func(yield func(*R, error) bool) {
		for batch, err := range batchSeq {
			if err != nil {
				yield(nil, err)
				return
			}
			// 逐条 yield
			for _, item := range batch.Items {
				if !yield(item, nil) {
					// 调用方通过 break 提前终止
					return
				}
			}
		}
	}
}

// resolveInitialCursorValues 解析初始游标值
// 优先级：cursorValues（方案B：显式设置）> start（方案A：复用 start 作为单字段数值游标）
// 返回 nil 表示从数据集起始位置开始查询
// 参数:
//
//	cursorValues: 外部显式设置的游标初始值
//	start: 分页起始位置（当 cursorValues 为空且 start > 0 时，作为单字段数值游标的初始值）
func resolveInitialCursorValues(cursorValues []any, start uint32) []any {
	// 方案B：如果显式设置了 cursorValues，直接使用
	if len(cursorValues) > 0 {
		return cursorValues
	}

	// 方案A：如果 start > 0，将其作为单字段数值游标的初始值
	if start > 0 {
		return []any{start}
	}

	return nil
}

// appendMissingFields 将必需字段追加到字段投影中，保留原字段顺序并去重
// 游标分页依赖排序字段可见，避免投影裁剪导致下一页游标无法提取
func appendMissingFields(fields []string, required []string) []string {
	if len(fields) == 0 || len(required) == 0 {
		return fields
	}

	merged := make([]string, 0, len(fields)+len(required))
	merged = append(merged, fields...)
	merged = append(merged, required...)
	return sanitizeFields(merged)
}

// cursorSortFieldNames 提取游标排序字段名，用于补齐字段投影
func cursorSortFieldNames(fields []cursorSortField) []string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		names = append(names, field.Field)
	}

	return names
}
